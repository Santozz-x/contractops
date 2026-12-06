// Package fakerpc is an in-process Soroban JSON-RPC server for tests. It speaks
// the real wire protocol, so the real rpcclient (and its error behaviour) is
// exercised, and it can inject the faults the execution engine must survive:
// timeouts, dropped connections, HTTP 500, "accepted but the answer was lost",
// TRY_AGAIN_LATER and tx_bad_seq.
package fakerpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Fault is injected into one call of a method.
type Fault int

const (
	// FaultNone behaves normally (placeholder in a queue).
	FaultNone Fault = iota
	// FaultHang never answers until the client gives up (client timeout).
	FaultHang
	// FaultDrop closes the connection without answering. For sendTransaction the
	// transaction is NOT processed.
	FaultDrop
	// FaultProcessThenDrop processes the call, then closes the connection without
	// answering: the node may have queued the transaction but the caller never knows.
	FaultProcessThenDrop
	// FaultHTTP500 answers HTTP 500.
	FaultHTTP500
	// FaultTryAgainLater makes sendTransaction answer TRY_AGAIN_LATER (tx not queued).
	FaultTryAgainLater
)

// Server is the fake node.
type Server struct {
	*httptest.Server
	t testing.TB

	mu         sync.Mutex
	Passphrase string
	ledger     uint32
	closeTime  int64
	oldest     uint32
	accounts   map[string]int64  // address -> current sequence number
	instances  map[string]string // contract id -> wasm hash hex
	faults     map[string][]Fault
	calls      map[string]int
	sent       map[string]sentTx // hash -> tx
	status     map[string]txOutcome
	hang       chan struct{}

	// OnSend, when set, is called at the start of every sendTransaction, before the
	// node reacts, with the hash of the envelope. It must not call back into the Server.
	OnSend func(hash string)

	// Simulate overrides the simulateTransaction response; nil = a valid default.
	Simulate func(txB64 string) protocol.SimulateTransactionResponse
}

type sentTx struct {
	envelope string
	seq      int64
	source   string
}

type txOutcome struct {
	success bool
	ledger  uint32
}

// New starts a fake node with the testnet passphrase. It stops with the test.
func New(t testing.TB) *Server {
	t.Helper()
	s := &Server{
		t: t, Passphrase: "Test SDF Network ; September 2015",
		ledger: 1000, closeTime: 1_800_000_000, oldest: 1,
		accounts: map[string]int64{}, instances: map[string]string{},
		faults: map[string][]Fault{}, calls: map[string]int{}, sent: map[string]sentTx{},
		status: map[string]txOutcome{}, hang: make(chan struct{}),
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() { close(s.hang); s.Server.Close() })
	return s
}

// SetAccount registers an account with its current sequence number.
func (s *Server) SetAccount(addr string, seq int64) {
	s.mu.Lock()
	s.accounts[addr] = seq
	s.mu.Unlock()
}

// SetInstance registers a contract instance with its wasm hash.
func (s *Server) SetInstance(contractID, wasmHash string) {
	s.mu.Lock()
	s.instances[contractID] = wasmHash
	s.mu.Unlock()
}

// SetLedger sets the latest ledger, its close time and the oldest retained ledger.
func (s *Server) SetLedger(latest uint32, closeTime int64, oldest uint32) {
	s.mu.Lock()
	s.ledger, s.closeTime, s.oldest = latest, closeTime, oldest
	s.mu.Unlock()
}

// Inject queues faults for a method ("sendTransaction", "getTransaction", ...); one per call.
func (s *Server) Inject(method string, faults ...Fault) {
	s.mu.Lock()
	s.faults[method] = append(s.faults[method], faults...)
	s.mu.Unlock()
}

// Confirm makes getTransaction report the transaction as included.
func (s *Server) Confirm(hash string, success bool) {
	s.mu.Lock()
	s.status[hash] = txOutcome{success: success, ledger: s.ledger}
	s.mu.Unlock()
}

// Calls returns how many times a method was called.
func (s *Server) Calls(method string) int { s.mu.Lock(); defer s.mu.Unlock(); return s.calls[method] }

// SentHashes returns the hashes of every transaction the node accepted for processing.
func (s *Server) SentHashes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sent))
	for h := range s.sent {
		out = append(out, h)
	}
	return out
}

// Received reports whether a transaction hash reached the node.
func (s *Server) Received(hash string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sent[hash]
	return ok
}

type rpcReq struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	var req rpcReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.calls[req.Method]++
	fault := FaultNone
	if q := s.faults[req.Method]; len(q) > 0 {
		fault, s.faults[req.Method] = q[0], q[1:]
	}
	s.mu.Unlock()

	switch fault {
	case FaultHang:
		select {
		case <-r.Context().Done():
		case <-s.hang:
		}
		return
	case FaultDrop:
		dropConn(w)
		return
	case FaultHTTP500:
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}

	result, rpcErr := s.dispatch(req, fault)
	if fault == FaultProcessThenDrop {
		dropConn(w)
		return
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(req.ID)}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func dropConn(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if c, _, err := hj.Hijack(); err == nil {
			_ = c.Close()
		}
	}
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *Server) dispatch(req rpcReq, fault Fault) (any, *rpcError) {
	switch req.Method {
	case "getHealth":
		return map[string]any{"status": "healthy", "latestLedger": s.ledgerNow(), "oldestLedger": 1, "ledgerRetentionWindow": 120960}, nil
	case "getNetwork":
		return protocol.GetNetworkResponse{Passphrase: s.Passphrase, ProtocolVersion: 25}, nil
	case "getLatestLedger":
		return map[string]any{"id": "x", "protocolVersion": 25, "sequence": s.ledgerNow()}, nil
	case "getLedgerEntries":
		return s.ledgerEntries(req.Params)
	case "simulateTransaction":
		var p protocol.SimulateTransactionRequest
		_ = json.Unmarshal(req.Params, &p)
		if s.Simulate != nil {
			return s.Simulate(p.Transaction), nil
		}
		return DefaultSimulation(s.ledgerNow()), nil
	case "sendTransaction":
		var p protocol.SendTransactionRequest
		_ = json.Unmarshal(req.Params, &p)
		if s.OnSend != nil {
			if g, err := txnbuild.TransactionFromXDR(p.Transaction); err == nil {
				if tx, ok := g.Transaction(); ok {
					h, _ := tx.HashHex(s.Passphrase)
					s.OnSend(h)
				}
			}
		}
		return s.sendTransaction(p.Transaction, fault), nil
	case "getTransaction":
		var p protocol.GetTransactionRequest
		_ = json.Unmarshal(req.Params, &p)
		return s.getTransaction(p.Hash), nil
	default:
		return nil, &rpcError{Code: -32601, Message: "method not found"}
	}
}

func (s *Server) ledgerNow() uint32 { s.mu.Lock(); defer s.mu.Unlock(); return s.ledger }

func (s *Server) ledgerEntries(params json.RawMessage) (any, *rpcError) {
	var p protocol.GetLedgerEntriesRequest
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, &rpcError{Code: -32602, Message: "invalid params"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []protocol.LedgerEntryResult
	for _, k := range p.Keys {
		var key xdr.LedgerKey
		if err := xdr.SafeUnmarshalBase64(k, &key); err != nil {
			return nil, &rpcError{Code: -32602, Message: "invalid key"}
		}
		switch key.Type {
		case xdr.LedgerEntryTypeAccount:
			addr := key.Account.AccountId.Address()
			seq, ok := s.accounts[addr]
			if !ok {
				continue
			}
			data := xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeAccount, Account: &xdr.AccountEntry{
				AccountId: key.Account.AccountId, Balance: 1_000_000_000, SeqNum: xdr.SequenceNumber(seq)}}
			b64, _ := xdr.MarshalBase64(data)
			entries = append(entries, protocol.LedgerEntryResult{KeyXDR: k, DataXDR: b64, LastModifiedLedger: s.ledger})
		case xdr.LedgerEntryTypeContractData:
			if key.ContractData.Contract.ContractId == nil {
				continue
			}
			id, _ := strkey.Encode(strkey.VersionByteContract, key.ContractData.Contract.ContractId[:])
			hash, ok := s.instances[id]
			if !ok {
				continue
			}
			var h xdr.Hash
			for i := 0; i < 32; i++ {
				var v byte
				for _, c := range hash[i*2 : i*2+2] {
					v <<= 4
					switch {
					case c >= '0' && c <= '9':
						v |= byte(c - '0')
					default:
						v |= byte(c-'a') + 10
					}
				}
				h[i] = v
			}
			data := xdr.LedgerEntryData{Type: xdr.LedgerEntryTypeContractData, ContractData: &xdr.ContractDataEntry{
				Contract: key.ContractData.Contract, Key: key.ContractData.Key, Durability: key.ContractData.Durability,
				Val: xdr.ScVal{Type: xdr.ScValTypeScvContractInstance, Instance: &xdr.ScContractInstance{
					Executable: xdr.ContractExecutable{Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &h}}}}}
			b64, _ := xdr.MarshalBase64(data)
			live := s.ledger + 100000
			entries = append(entries, protocol.LedgerEntryResult{KeyXDR: k, DataXDR: b64, LastModifiedLedger: s.ledger, LiveUntilLedgerSeq: &live})
		}
	}
	return protocol.GetLedgerEntriesResponse{Entries: entries, LatestLedger: s.ledger}, nil
}

// TxBadSeqResult is the base64 TransactionResult of a tx_bad_seq rejection.
func TxBadSeqResult() string {
	r := xdr.TransactionResult{Result: xdr.TransactionResultResult{Code: xdr.TransactionResultCodeTxBadSeq}}
	b64, _ := xdr.MarshalBase64(r)
	return b64
}

func (s *Server) sendTransaction(env string, fault Fault) protocol.SendTransactionResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := protocol.SendTransactionResponse{LatestLedger: s.ledger, LatestLedgerCloseTime: s.closeTime}
	g, err := txnbuild.TransactionFromXDR(env)
	if err != nil {
		resp.Status = "ERROR"
		return resp
	}
	tx, _ := g.Transaction()
	hash, _ := tx.HashHex(s.Passphrase)
	resp.Hash = hash
	if fault == FaultTryAgainLater {
		resp.Status = "TRY_AGAIN_LATER"
		return resp
	}
	if _, dup := s.sent[hash]; dup {
		resp.Status = "DUPLICATE"
		return resp
	}
	src := tx.SourceAccount().AccountID
	if cur, ok := s.accounts[src]; ok && tx.SequenceNumber() != cur+1 {
		resp.Status = "ERROR"
		resp.ErrorResultXDR = TxBadSeqResult()
		return resp
	}
	s.sent[hash] = sentTx{envelope: env, seq: tx.SequenceNumber(), source: src}
	resp.Status = "PENDING"
	return resp
}

func (s *Server) getTransaction(hash string) protocol.GetTransactionResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	resp := protocol.GetTransactionResponse{LatestLedger: s.ledger, LatestLedgerCloseTime: s.closeTime,
		OldestLedger: s.oldest, OldestLedgerCloseTime: s.closeTime - 100000}
	resp.TransactionHash = hash
	out, ok := s.status[hash]
	if !ok {
		resp.Status = protocol.TransactionStatusNotFound
		return resp
	}
	if out.success {
		resp.Status = protocol.TransactionStatusSuccess
	} else {
		resp.Status = protocol.TransactionStatusFailed
	}
	resp.Ledger = out.ledger
	res := xdr.TransactionResult{FeeCharged: 100, Result: xdr.TransactionResultResult{Code: xdr.TransactionResultCodeTxSuccess, Results: &[]xdr.OperationResult{}}}
	if !out.success {
		res.Result = xdr.TransactionResultResult{Code: xdr.TransactionResultCodeTxFailed, Results: &[]xdr.OperationResult{}}
	}
	resp.ResultXDR, _ = xdr.MarshalBase64(res)
	if st, ok := s.sent[hash]; ok {
		resp.EnvelopeXDR = st.envelope
	}
	return resp
}

// DefaultSimulation is a valid, minimal successful simulation response.
func DefaultSimulation(ledger uint32) protocol.SimulateTransactionResponse {
	data := xdr.SorobanTransactionData{
		Resources:   xdr.SorobanResources{Instructions: 1_000_000, DiskReadBytes: 1000, WriteBytes: 1000},
		ResourceFee: 50_000,
	}
	dataB64, _ := xdr.MarshalBase64(data)
	ret, _ := xdr.MarshalBase64(xdr.ScVal{Type: xdr.ScValTypeScvVoid})
	auth := []string{}
	return protocol.SimulateTransactionResponse{
		TransactionDataXDR: dataB64, MinResourceFee: 40_000, LatestLedger: ledger,
		Results: []protocol.SimulateHostFunctionResult{{AuthXDR: &auth, ReturnValueXDR: &ret}},
	}
}

// SourceAccountAuth returns a base64 auth entry with source-account credentials.
func SourceAccountAuth(contract xdr.ScAddress, function string) string {
	e := xdr.SorobanAuthorizationEntry{
		Credentials: xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount},
		RootInvocation: xdr.SorobanAuthorizedInvocation{Function: xdr.SorobanAuthorizedFunction{
			Type:       xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
			ContractFn: &xdr.InvokeContractArgs{ContractAddress: contract, FunctionName: xdr.ScSymbol(function)}}},
	}
	b64, _ := xdr.MarshalBase64(e)
	return b64
}

// WaitFor polls cond until true or the timeout, failing the test on timeout.
func WaitFor(t testing.TB, what string, d time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
