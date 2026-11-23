package auth

import (
	"encoding/base64"
	"testing"

	"github.com/issei-m/sbx-hostcall/internal/config"
)

func TestNewToken(t *testing.T) {
	a, b := NewToken(), NewToken()
	if a == b {
		t.Fatal("tokens repeat")
	}
	if len(a) != 43 {
		t.Errorf("len = %d, want 43", len(a))
	}
	raw, err := base64.RawURLEncoding.DecodeString(a)
	if err != nil || len(raw) != 32 {
		t.Errorf("decode: %v, %d bytes", err, len(raw))
	}
}

func TestRegistry(t *testing.T) {
	sa := &config.Sandbox{Name: "a"}
	sb := &config.Sandbox{Name: "b"}
	var r Registry
	ta, tb := NewToken(), NewToken()
	r.Add(ta, sa)
	r.Add(tb, sb)

	if r.Len() != 2 {
		t.Errorf("Len = %d", r.Len())
	}
	if got := r.Lookup(ta); got != sa {
		t.Errorf("Lookup(a) = %v", got)
	}
	if got := r.Lookup(tb); got != sb {
		t.Errorf("Lookup(b) = %v", got)
	}
	for _, bad := range []string{"", ta[:42], ta + "x", NewToken()} {
		if got := r.Lookup(bad); got != nil {
			t.Errorf("Lookup(%q) = %v, want nil", bad, got)
		}
	}
	for _, e := range r.entries {
		if string(e.digest[:]) == ta || string(e.digest[:]) == tb {
			t.Error("plaintext token stored")
		}
	}
}
