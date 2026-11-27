package httpapi_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestBotDriversRejectsAnonymousAndOmitsUnqualifiedCandidates(t *testing.T) {
	const path = "/api/v1/bot-drivers"
	e := botEnv(t, true)
	if status := e.do(t, http.MethodGet, path, nil, nil); status != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", status)
	}
	e.login(t)
	var body struct {
		Combinations []json.RawMessage `json:"combinations"`
	}
	if status := e.do(t, http.MethodGet, path, nil, &body); status != http.StatusOK || body.Combinations == nil || len(body.Combinations) != 0 {
		t.Fatalf("driver options (no qualified external candidate): %d %+v", status, body)
	}
}
