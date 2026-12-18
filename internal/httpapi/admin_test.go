package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/deervery/raku-sika-hub/internal/printer"
)

func TestMountAdminServesEmbeddedGUI(t *testing.T) {
	srv := &Server{}
	mux := http.NewServeMux()
	if err := srv.mountAdmin(mux); err != nil {
		t.Fatalf("mountAdmin: %v", err)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for /admin/, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "RakuSika Hub 保守") {
		t.Fatal("admin page body was not served")
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin", nil))
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected /admin to redirect, got %d", rec.Code)
	}
}

func TestHandlePrinterJobResult(t *testing.T) {
	h := &Handler{printer: &printer.Brother{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/printer/jobs/{id}/result", h.HandlePrinterJobResult)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/printer/jobs/Q-1/result", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/printer/jobs/Q-abc/result", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("non-numeric id: got %d %s", rec.Code, rec.Body)
	}

	// No result file (yet): the job is reported as not finished. The job
	// number is far beyond any a test machine's /run could hold.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/printer/jobs/Q-987654321/result", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("unknown job: got %d %s", rec.Code, rec.Body)
	}
	var body JobResultResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Finished || body.JobID != "Q-987654321" || body.Status != "ok" {
		t.Fatalf("body = %+v", body)
	}
}
