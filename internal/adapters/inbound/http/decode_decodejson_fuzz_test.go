package http

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// FuzzDecodeJSONAcceptsOnlyOneJSONValue: any request body either decodes or is rejected; an accepted
// body is exactly one JSON value (trailing data, including a stray closing bracket, is never accepted).
func FuzzDecodeJSONAcceptsOnlyOneJSONValue(f *testing.F) {
	for _, s := range []string{`{}`, `{"a":1}`, `{} {}`, `{}}`, `{}]`, `[1]`, `null`, `{"a":`, ``} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var dst map[string]any
		if err := decodeJSON(httptest.NewRequest("POST", "/", bytes.NewReader(body)), &dst); err != nil {
			return
		}
		if !json.Valid(body) {
			t.Fatalf("decodeJSON accepted invalid JSON %q", body)
		}
	})
}
