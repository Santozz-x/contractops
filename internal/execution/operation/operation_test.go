package operation

import (
	"errors"
	"testing"
)

func TestTerminalStatesHaveNoExit(t *testing.T) {
	for _, from := range All {
		for _, to := range All {
			if from.Terminal() && CanTransition(from, to) {
				t.Errorf("%s -> %s allowed out of a terminal state", from, to)
			}
		}
	}
}

func TestNoSelfTransitionsAndKnownCount(t *testing.T) {
	n := 0
	for _, from := range All {
		for _, to := range All {
			if from == to && CanTransition(from, to) {
				t.Errorf("self transition %s allowed", from)
			}
			if CanTransition(from, to) {
				n++
			}
		}
	}
	if n != 16 {
		t.Fatalf("%d legal transitions, interfaces.md 9.1 has 16", n)
	}
}

func TestKeyRulesFromTheDesign(t *testing.T) {
	legal := [][2]State{{Signing, Submitted}, {Submitted, PendingReconciliation}, {Submitted, Simulating}, {PendingReconciliation, Expired}}
	for _, p := range legal {
		if !CanTransition(p[0], p[1]) {
			t.Errorf("%s -> %s must be legal", p[0], p[1])
		}
	}
	illegal := [][2]State{
		{Simulating, Submitted},             // cannot skip signing
		{Signing, Simulating},               // nothing leaves SIGNING except SUBMITTED or FAILED
		{PendingReconciliation, Simulating}, // never rebuild a tx whose outcome is unknown
		{PendingReconciliation, Submitted},  // never resend from reconciliation
		{Received, Submitted},
		{Submitted, Received},
	}
	for _, p := range illegal {
		if CanTransition(p[0], p[1]) {
			t.Errorf("%s -> %s must be illegal", p[0], p[1])
		}
	}
	if CanTransition("BOGUS", Failed) || CanTransition(Received, "BOGUS") {
		t.Error("unknown states must not transition")
	}
}

func TestValidateData(t *testing.T) {
	ok := Data{Actor: "w", ReasonCode: "X"}
	send := Data{Actor: "w", ReasonCode: "SIGNED", TxHash: "h", SignedEnvelopeXDR: "e", Sequence: 5, MaxTime: 9}
	pin := Data{Actor: "w", ReasonCode: "VALID", DeploymentID: "d", ContractID: "c", WasmHash: "w", SourceAccount: "a"}
	cases := []struct {
		name     string
		from, to State
		d        Data
		wantErr  bool
	}{
		{"plain", Received, Validating, ok, false},
		{"missing actor", Received, Validating, Data{ReasonCode: "X"}, true},
		{"missing reason", Received, Validating, Data{Actor: "w"}, true},
		{"send ok", Signing, Submitted, send, false},
		{"send without tx", Signing, Submitted, ok, true},
		{"send with zero sequence", Signing, Submitted, Data{Actor: "w", ReasonCode: "X", TxHash: "h", SignedEnvelopeXDR: "e", MaxTime: 9}, true},
		{"tx data on a non-send move", Simulating, Signing, send, true},
		{"pin ok", Validating, Simulating, pin, false},
		{"pin incomplete", Validating, Simulating, ok, true},
		{"tx data while pinning", Validating, Simulating, Data{Actor: "w", ReasonCode: "X", DeploymentID: "d", ContractID: "c", WasmHash: "w", SourceAccount: "a", TxHash: "h"}, true},
		{"pin data on another move", Simulating, Failed, pin, true},
		{"result on confirm", Submitted, Confirmed, Data{Actor: "r", ReasonCode: "OK", ResultXDR: "x"}, false},
		{"result on expire", Submitted, Expired, Data{Actor: "r", ReasonCode: "X", ResultXDR: "x"}, true},
	}
	for _, c := range cases {
		err := ValidateData(c.from, c.to, c.d)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, wantErr %v", c.name, err, c.wantErr)
		}
		if err != nil && !errors.Is(err, ErrInvalidData) {
			t.Errorf("%s: err does not wrap ErrInvalidData", c.name)
		}
	}
}
