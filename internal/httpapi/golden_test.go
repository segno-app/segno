package httpapi

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Golden JSON contract tests (ADR-05). Each case is one request; the response status, the contract-relevant headers and
// the body (indented) are compared with testdata/contract/<name>.json, which are reviewed against api-v1.md.
// Run `go test ./internal/httpapi -update` to rewrite the files after a deliberate change, then review the diff.

var update = flag.Bool("update", false, "rewrite golden files")

const goldenDir = "../../testdata/contract"

// goldenHeaders are recorded in the golden file; others (Date, Content-Length) are not.
var goldenHeaders = []string{"Content-Type", "Cache-Control", "Segno-Server-Time", "ETag", "WWW-Authenticate", "Retry-After"}

type golden struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    json.RawMessage   `json:"body"`
}

// checkGolden runs req against h and compares the response with the golden file name.
func checkGolden(t *testing.T, h http.Handler, req *http.Request, name string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	checkGoldenRec(t, rec, name, nil)
}

// checkGoldenRec compares a recorded response; replace maps random ids in the body to stable placeholders.
func checkGoldenRec(t *testing.T, rec *httptest.ResponseRecorder, name string, replace map[string]string) {
	t.Helper()
	if len(replace) > 0 {
		b := rec.Body.String()
		for from, to := range replace {
			b = strings.ReplaceAll(b, from, to)
		}
		rec.Body.Reset()
		rec.Body.WriteString(b)
	}
	got := golden{Status: rec.Code, Headers: map[string]string{}}
	for _, k := range goldenHeaders {
		if v := rec.Header().Get(k); v != "" {
			got.Headers[k] = v
		}
	}
	var body bytes.Buffer
	if rec.Body.Len() > 0 {
		if err := json.Indent(&body, rec.Body.Bytes(), "    ", "  "); err != nil {
			t.Fatalf("%s: body is not JSON: %v: %s", name, err, rec.Body.Bytes())
		}
		got.Body = body.Bytes()
	}
	gotBytes, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	gotBytes = append(gotBytes, '\n')

	path := filepath.Join(goldenDir, name+".json")
	if *update {
		if err := os.WriteFile(path, gotBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if !bytes.Equal(normalize(t, want), normalize(t, gotBytes)) {
		t.Errorf("%s: response differs from %s\n--- got\n%s", name, path, gotBytes)
	}
}

// normalize re-encodes JSON so whitespace differences in hand-edited golden files do not matter.
func normalize(t *testing.T, b []byte) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("golden JSON: %v", err)
	}
	out, _ := json.Marshal(v)
	return out
}
