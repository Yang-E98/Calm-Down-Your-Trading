package notify

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNtfy2xxIsSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Priority") != "5" {
			t.Errorf("priority=%s", r.Header.Get("Priority"))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	n := NewNtfy(srv.URL, "topic")
	if err := n.Send(context.Background(), "t", "m", 5); err != nil {
		t.Fatal(err)
	}
}

func TestNtfy4xxIsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	n := NewNtfy(srv.URL, "topic")
	err := n.Send(context.Background(), "t", "m", 5)
	var se StatusError
	if !errors.As(err, &se) || se.Status != 403 {
		t.Fatalf("got %v", err)
	}
}

func TestIsConfigured(t *testing.T) {
	if IsConfigured(Noop{}) || IsConfigured(nil) || IsConfigured(NewNtfy("", "")) {
		t.Fatal("Noop/空 topic 不得视为已配置")
	}
	if !IsConfigured(NewNtfy("https://ntfy.sh", "abc")) {
		t.Fatal("有 url+topic 应视为已配置")
	}
}
