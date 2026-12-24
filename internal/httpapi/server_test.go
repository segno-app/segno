package httpapi

import (
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 8, 10, 15, 30, 123_000_000, time.UTC)

func testServer() *Server {
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.Now = func() time.Time { return fixedNow }
	return s
}

func TestHealthGolden(t *testing.T) {
	s := testServer()
	h := s.Handler()
	checkGolden(t, h, httptest.NewRequest("GET", "/api/v1/health", nil), "health_starting")
	s.SetStatus(StatusOK)
	checkGolden(t, h, httptest.NewRequest("GET", "/api/v1/health", nil), "health_ok")
}

func TestNotFoundGolden(t *testing.T) {
	checkGolden(t, testServer().Handler(), httptest.NewRequest("GET", "/api/v1/nope", nil), "error_not_found")
}
