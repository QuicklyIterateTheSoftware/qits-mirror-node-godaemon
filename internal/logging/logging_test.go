package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

func TestSecretsNeverReachTheLog(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelDebug)
	log.Info("dialling with Authorization: Bearer abc.def-123", "token", "token-value",
		"clientSecret", "s3cr3t", "detail", "client_secret=hunter2&x=1", "other", Secret("tok-9"),
		"error", errors.New("token=in-an-error"))
	log.With("access_token", "reg-1").Warn(`answer {"access_token":"plain-1","x":"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJ4In0.c2lnbmF0dXJl"}`)
	log.Info("grouped", slog.Group("g", "password", "pw-1", "fine", "kept"))
	out := buf.String()
	for _, secret := range []string{"abc.def-123", "token-value", "s3cr3t", "hunter2", "tok-9", "in-an-error", "reg-1", "plain-1", "eyJhbGci", "pw-1"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q leaked:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "g.fine=kept") {
		t.Error(out)
	}
}

func TestASecretPrintsRedactedUnderEveryVerb(t *testing.T) {
	type holder struct{ S Secret }
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
		for _, value := range []any{Secret("s3cret"), holder{"s3cret"}, &holder{"s3cret"}} {
			if out := fmt.Sprintf(verb, value); !strings.Contains(out, Redacted) {
				t.Errorf("%s of %T: %s", verb, value, out)
			}
		}
	}
	if out, _ := json.Marshal(holder{"s3cret"}); strings.Contains(string(out), "s3cret") {
		t.Error(string(out))
	}
}

func TestTheOperatorsLinesPassUnchanged(t *testing.T) {
	for _, line := range []string{
		"initial sync complete: 12 repositories held after 3 s",
		"filled sha256:0123456789abcdef from registry.qits.example.org (12 bytes in 3 ms)",
		"artifacts: a token was obtained; the cache is ready once its directory is writable",
	} {
		if got := Redact(line); got != line {
			t.Errorf("%q became %q", line, got)
		}
	}
}
