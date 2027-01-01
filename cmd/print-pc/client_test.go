package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

// redirectTransport answers the first request with a redirect and any later
// request with a successful heartbeat, without opening a socket.
type redirectTransport struct {
	mu       sync.Mutex
	requests []*http.Request
	location string
}

func (rt *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.requests = append(rt.requests, req)
	n := len(rt.requests)
	location := rt.location
	rt.mu.Unlock()
	if n == 1 {
		return &http.Response{
			StatusCode: http.StatusFound,
			Status:     "302 Found",
			Header:     http.Header{"Location": []string{location}},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
		Request:    req,
	}, nil
}

func TestClientRefusesUnsafeRedirect(t *testing.T) {
	const token = "harbour-test-token-9f2a"
	cases := []struct {
		name     string
		location string
	}{
		{"http downgrade", "http://print.example.test/print-pc/v1/heartbeat"},
		{"different host", "https://other.example.test/print-pc/v1/heartbeat"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, err := NewClient(Config{
				ServiceURL: "https://print.example.test",
				PrintPCID:  "harbour-front-pc",
				Token:      token,
			})
			if err != nil {
				t.Fatalf("NewClient() error = %v", err)
			}
			defer client.Close()
			rt := &redirectTransport{location: tc.location}
			client.http.Transport = rt

			if err := client.Heartbeat(context.Background()); err == nil {
				t.Fatal("Heartbeat() error = nil, want the redirect to be refused")
			}

			rt.mu.Lock()
			defer rt.mu.Unlock()
			if len(rt.requests) != 1 {
				t.Fatalf("transport saw %d requests, want 1: the redirect must not be followed", len(rt.requests))
			}
			for _, req := range rt.requests[1:] {
				if req.Header.Get("Authorization") != "" {
					t.Fatal("a redirected request carried the bearer token")
				}
			}
		})
	}
}
