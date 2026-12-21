package signedreq

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
)

func TestSignatureCoversEveryField(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	h, _ := HashArgs([]any{map[string]any{"role": "reader"}})
	r := Request{Kind: KindSignal, Namespace: "ns", WorkflowID: "device/d-1", Name: "heartbeat", ArgsHash: h}
	e := &Envelope{KeyID: "k1", IssuedAt: 100, Nonce: "n"}
	sign(priv, r, e)
	if !verify(pub, r, e) {
		t.Fatal("valid signature rejected")
	}
	other, _ := HashArgs([]any{map[string]any{"role": "admin"}})
	for name, bad := range map[string]Request{
		"kind":     {Kind: KindUpdate, Namespace: "ns", WorkflowID: "device/d-1", Name: "heartbeat", ArgsHash: h},
		"ns":       {Kind: KindSignal, Namespace: "other", WorkflowID: "device/d-1", Name: "heartbeat", ArgsHash: h},
		"workflow": {Kind: KindSignal, Namespace: "ns", WorkflowID: "device/d-2", Name: "heartbeat", ArgsHash: h},
		"name":     {Kind: KindSignal, Namespace: "ns", WorkflowID: "device/d-1", Name: "approve", ArgsHash: h},
		"args":     {Kind: KindSignal, Namespace: "ns", WorkflowID: "device/d-1", Name: "heartbeat", ArgsHash: other},
	} {
		if verify(pub, bad, e) {
			t.Errorf("signature still valid after changing %s", name)
		}
	}
	for name, mut := range map[string]func(*Envelope){
		"kid":   func(x *Envelope) { x.KeyID = "k2" },
		"iat":   func(x *Envelope) { x.IssuedAt = 101 },
		"nonce": func(x *Envelope) { x.Nonce = "m" },
	} {
		c := *e
		mut(&c)
		if verify(pub, r, &c) {
			t.Errorf("signature still valid after changing %s", name)
		}
	}
}

func TestArgsHashIsCanonical(t *testing.T) {
	type req struct {
		B int    `json:"b"`
		A string `json:"a"`
	}
	a, _ := HashArgs([]any{req{B: 1, A: "x"}})
	b, _ := HashArgs([]any{map[string]any{"a": "x", "b": 1}})
	if a != b {
		t.Fatal("struct and map with the same fields should hash the same")
	}
	n1, _ := HashArgs(nil)
	n2, _ := HashArgs([]any{})
	if n1 != n2 {
		t.Fatal("nil and empty args should hash the same")
	}
	big1, _ := HashArgs([]any{9007199254740993})
	big2, _ := HashArgs([]any{9007199254740992})
	if big1 == big2 {
		t.Fatal("large integers must not lose precision")
	}
}
