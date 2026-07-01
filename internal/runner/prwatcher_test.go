package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseOwnerRepo(t *testing.T) {
	o, r, err := parseOwnerRepo("https://github.com/acme/demo.git")
	if err != nil || o != "acme" || r != "demo" {
		t.Fatalf("parseOwnerRepo = %q/%q, %v", o, r, err)
	}
	if _, _, err := parseOwnerRepo("not a url"); err == nil {
		t.Fatalf("expected error for bad url")
	}
}

func TestBuildCreatePRRequest(t *testing.T) {
	req, err := buildCreatePRRequest("https://github.com/acme/demo.git", "pico/abc", "main", "ghs_x", "title", "body")
	if err != nil {
		t.Fatal(err)
	}
	if req.URL.String() != "https://api.github.com/repos/acme/demo/pulls" {
		t.Fatalf("url: %s", req.URL)
	}
	if req.Header.Get("Authorization") != "Bearer ghs_x" {
		t.Fatalf("auth header: %q", req.Header.Get("Authorization"))
	}
	if req.Header.Get("Accept") != "application/vnd.github+json" {
		t.Fatalf("accept header: %q", req.Header.Get("Accept"))
	}
	b, _ := io.ReadAll(req.Body)
	s := string(b)
	if !strings.Contains(s, `"head":"pico/abc"`) || !strings.Contains(s, `"base":"main"`) || !strings.Contains(s, `"title":"title"`) {
		t.Fatalf("body: %s", s)
	}
}

func TestCreatePRAlreadyExists(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity) // 422: PR already exists
		_, _ = w.Write([]byte(`{"message":"Validation Failed","errors":[{"message":"A pull request already exists for acme:pico/abc."}]}`))
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/repos/acme/demo/pulls", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	err = createPR(context.Background(), srv.Client(), req)
	if err != nil {
		t.Fatalf("422 (already exists) should be success, got: %v", err)
	}
}

func TestCreatePRServerErrorFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"Internal Server Error"}`))
	}))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/repos/acme/demo/pulls", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	err = createPR(context.Background(), srv.Client(), req)
	if err == nil {
		t.Fatal("expected error for 500 response, got nil")
	}
}
