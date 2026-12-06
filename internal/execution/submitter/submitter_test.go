package submitter_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/submitter"
	"contractops/internal/testutil/fakerpc"
)

const contract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"

type rig struct {
	srv *fakerpc.Server
	sub *submitter.RPCSubmitter
	kp  *keypair.Full
}

func newRig(t *testing.T) *rig {
	t.Helper()
	srv := fakerpc.New(t)
	kp, _ := keypair.Random()
	srv.SetAccount(kp.Address(), 9)
	client := rpcclient.NewClient(srv.URL, &http.Client{Timeout: 300 * time.Millisecond})
	return &rig{srv: srv, sub: submitter.New(client), kp: kp}
}

func (r *rig) signed(t *testing.T, seq int64) execution.SignedTx {
	t.Helper()
	b := builder.NewTxBuilder(builder.Config{TTL: time.Minute}, clock.NewFake(time.Unix(1_800_000_000, 0)))
	u, err := b.Build(context.Background(), execution.Call{Deployment: registry.Deployment{ContractID: contract},
		Method: "deposit", SourceAccount: r.kp.Address()}, seq)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := txnbuild.TransactionFromXDR(u.EnvelopeXDR)
	tx, _ := g.Transaction()
	st, err := tx.Sign(network.TestNetworkPassphrase, r.kp)
	if err != nil {
		t.Fatal(err)
	}
	env, _ := st.Base64()
	h, _ := st.HashHex(network.TestNetworkPassphrase)
	return execution.SignedTx{PreparedTx: execution.PreparedTx{TxHash: h, SourceAccount: r.kp.Address(), Sequence: seq}, SignedEnvelopeXDR: env}
}

func TestAcceptedThenDuplicate(t *testing.T) {
	r := newRig(t)
	tx := r.signed(t, 10)
	res, err := r.sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeAccepted || res.TxHash != tx.TxHash || res.LatestLedger == 0 {
		t.Fatalf("first = %+v, %v", res, err)
	}
	res, err = r.sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeDuplicate {
		t.Fatalf("second = %+v, %v", res, err)
	}
	if res.Outcome.Definitive() {
		t.Fatal("DUPLICATE must not be definitive-not-queued")
	}
}

func TestTryAgainLaterIsDefinitiveAndNotQueued(t *testing.T) {
	r := newRig(t)
	tx := r.signed(t, 10)
	r.srv.Inject("sendTransaction", fakerpc.FaultTryAgainLater)
	res, err := r.sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeTryAgainLater || !res.Outcome.Definitive() {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if r.srv.Received(tx.TxHash) {
		t.Fatal("TRY_AGAIN_LATER must not queue the transaction")
	}
}

func TestBadSequenceIsRejectedWithDecodableCode(t *testing.T) {
	r := newRig(t)
	res, err := r.sub.Submit(context.Background(), r.signed(t, 99)) // chain is at 9, so only 10 is valid
	if err != nil || res.Outcome != submitter.OutcomeRejected || !res.Outcome.Definitive() {
		t.Fatalf("res = %+v, %v", res, err)
	}
	if !submitter.IsBadSeq(res.ErrorResultXDR) || submitter.ResultCode(res.ErrorResultXDR) == "" {
		t.Fatalf("error result not decodable as bad seq: %q", res.ErrorResultXDR)
	}
	if submitter.IsBadSeq("") || submitter.IsBadSeq("garbage") || submitter.ResultCode("garbage") != "" {
		t.Fatal("IsBadSeq/ResultCode accept junk")
	}
}

func TestEveryTransportFailureIsAmbiguousNeverAnError(t *testing.T) {
	for name, f := range map[string]fakerpc.Fault{
		"timeout": fakerpc.FaultHang, "dropped": fakerpc.FaultDrop, "http 500": fakerpc.FaultHTTP500, "answer lost": fakerpc.FaultProcessThenDrop,
	} {
		r := newRig(t)
		tx := r.signed(t, 10)
		r.srv.Inject("sendTransaction", f)
		res, err := r.sub.Submit(context.Background(), tx)
		if err != nil || res.Outcome != submitter.OutcomeAmbiguous || res.TxHash != tx.TxHash {
			t.Errorf("%s: res = %+v, err = %v", name, res, err)
		}
		if res.Outcome.Definitive() {
			t.Errorf("%s: ambiguous outcome reported as definitive", name)
		}
		if calls := r.srv.Calls("sendTransaction"); calls != 1 {
			t.Errorf("%s: %d sendTransaction calls, the submitter must never retry", name, calls)
		}
	}
}

func TestAnsweredButAmbiguousThenTheNodeKnowsTheTransaction(t *testing.T) {
	// The node queued the transaction but the answer was lost: Submit says AMBIGUOUS,
	// and the node does hold it (this is why a timeout must never trigger a rebuild).
	r := newRig(t)
	tx := r.signed(t, 10)
	r.srv.Inject("sendTransaction", fakerpc.FaultProcessThenDrop)
	res, _ := r.sub.Submit(context.Background(), tx)
	if res.Outcome != submitter.OutcomeAmbiguous || !r.srv.Received(tx.TxHash) {
		t.Fatalf("res = %+v, received = %v", res, r.srv.Received(tx.TxHash))
	}
}

func TestContextCancelledMidCallIsAmbiguous(t *testing.T) {
	r := newRig(t)
	tx := r.signed(t, 10)
	r.srv.Inject("sendTransaction", fakerpc.FaultHang)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res, err := r.sub.Submit(ctx, tx)
	if err != nil || res.Outcome != submitter.OutcomeAmbiguous {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

type lyingRPC struct{ hash, status string }

func (l lyingRPC) SendTransaction(context.Context, protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error) {
	return protocol.SendTransactionResponse{Hash: l.hash, Status: l.status}, nil
}

func TestHashMismatchFailsLoudly(t *testing.T) {
	r := newRig(t)
	tx := r.signed(t, 10)
	other := "0"
	if tx.TxHash[0] == '0' { // always differ from the real hash, whatever the random key produced
		other = "1"
	}
	s := submitter.New(lyingRPC{hash: other + tx.TxHash[1:], status: "PENDING"})
	res, err := s.Submit(context.Background(), tx)
	if !errors.Is(err, submitter.ErrHashMismatch) || res.Outcome != submitter.OutcomeAmbiguous {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
}

func TestUnknownStatusIsAmbiguousAndInputsAreChecked(t *testing.T) {
	r := newRig(t)
	tx := r.signed(t, 10)
	s := submitter.New(lyingRPC{hash: tx.TxHash, status: "SOMETHING_NEW"})
	res, err := s.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeAmbiguous {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if _, err := r.sub.Submit(context.Background(), execution.SignedTx{}); err == nil {
		t.Fatal("empty SignedTx accepted")
	}
}
