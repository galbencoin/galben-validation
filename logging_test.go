// Stable causes and messages of the validator.

package validation

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"galben.org/node/internal/identity"
	"galben.org/node/internal/state"
)

func TestCauses(t *testing.T) {
	for want, err := range map[string]error{
		"none":               nil,
		"insufficient_funds": fmt.Errorf("private: %w", state.ErrBalance),
		"invalid_signature":  fmt.Errorf("private: %w", identity.ErrSignature),
		"capacity":           ErrCapacity,
		"other":              errors.New("private"),
	} {
		if got := Cause(err); got != want {
			t.Fatal(got, want)
		}
	}
	for s := Invalid; s <= ResourceLimit; s++ {
		if s.String() == "unknown" {
			t.Fatal("status without a name", s)
		}
	}
}

func TestBlockLogging(t *testing.T) {
	f := setup()
	var logs bytes.Buffer
	v := must(NewWithLogger(DefaultLimits(), slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))))
	b := f.candidate(f.initial)
	raw := must(b.MarshalBinary())
	if r := v.ValidateBytes(f.initial, raw, b.Header.ActivationTimestamp); r.Status != Valid {
		t.Fatal(r)
	}
	got := logs.String()
	if !strings.Contains(got, `"[validation] Block validated"`) || !strings.Contains(got, fmt.Sprintf(`"block_id":"%x"`, b.Hash)) ||
		!strings.Contains(got, `"status":"valid","cause":"none"`) || !strings.Contains(got, `"component":"validation"`) {
		t.Fatal(got)
	}
}
