package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRecoversFromTransientChatGPTFailures(t *testing.T) {
	for _, name := range []string{"unavailable", "truncated body", "connection lost"} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) > 1 {
					fmt.Fprintf(w, `{"id":%q,"mapping":{}}`, firstID)
					return
				}
				switch name {
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
				case "truncated body":
					w.Header().Set("Content-Length", "100")
					fmt.Fprint(w, `{"id":`)
				case "connection lost":
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					conn.Close()
				}
			})
			var waits []time.Duration
			client.wait = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			}
			if _, err := client.view(context.Background(), firstID); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 2 || !reflect.DeepEqual(waits, []time.Duration{250 * time.Millisecond}) {
				t.Fatalf("got %d requests and waits %v", requests.Load(), waits)
			}
		})
	}
}

func TestHTTPRetryLimitAndRetryAfter(t *testing.T) {
	for _, test := range []struct {
		name       string
		status     int
		retryAfter func() string
		requests   int32
		waits      []time.Duration
		dateDelay  bool
	}{
		{name: "unavailable", status: 503, requests: 3, waits: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond}},
		{name: "forbidden", status: 403, requests: 1},
		{name: "seconds", status: 429, retryAfter: func() string { return "3" }, requests: 3, waits: []time.Duration{3 * time.Second, 3 * time.Second}},
		{name: "date", status: 429, retryAfter: func() string { return time.Now().Add(10 * time.Second).UTC().Format(http.TimeFormat) }, requests: 3, dateDelay: true},
		{name: "long wait", status: 429, retryAfter: func() string { return "120" }, requests: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if test.retryAfter != nil {
					w.Header().Set("Retry-After", test.retryAfter())
				}
				w.WriteHeader(test.status)
			})
			var waits []time.Duration
			client.wait = func(_ context.Context, delay time.Duration) error {
				waits = append(waits, delay)
				return nil
			}
			_, err := client.view(context.Background(), firstID)
			var httpErr *chatHTTPError
			if !errors.As(err, &httpErr) || httpErr.status != test.status {
				t.Fatalf("expected HTTP %d, got %v", test.status, err)
			}
			if requests.Load() != test.requests {
				t.Errorf("got %d requests, want %d", requests.Load(), test.requests)
			}
			if test.dateDelay {
				if len(waits) != 2 || waits[0] < 5*time.Second || waits[0] > 10*time.Second || waits[1] < 5*time.Second || waits[1] > 10*time.Second {
					t.Errorf("did not honor the HTTP date, waits were %v", waits)
				}
			} else if !reflect.DeepEqual(waits, test.waits) {
				t.Errorf("got waits %v, want %v", waits, test.waits)
			}
		})
	}
}

func TestCancellationStopsRetryWait(t *testing.T) {
	var requests atomic.Int32
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.wait = func(ctx context.Context, delay time.Duration) error {
		cancel()
		return waitForChatRetry(ctx, delay)
	}
	_, err := client.view(ctx, firstID)
	if !errors.Is(err, context.Canceled) || requests.Load() != 1 {
		t.Fatalf("expected cancellation after one request, got %v and %d requests", err, requests.Load())
	}
}

func TestCertificateFailureDoesNotRetry(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the client sent a request over untrusted TLS")
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	t.Cleanup(server.Close)
	client := newChatClient(credentials{accessToken: "test-token", accountID: "test-account"})
	client.origin = server.URL
	client.wait = func(_ context.Context, delay time.Duration) error {
		t.Errorf("unexpected retry wait %v", delay)
		return nil
	}
	if _, err := client.view(context.Background(), firstID); err == nil || connections.Load() != 1 {
		t.Fatalf("expected certificate failure after one connection, got %v and %d connections", err, connections.Load())
	}
}

func TestUnauthorizedOnlyRetriesWithRefreshedSameAccount(t *testing.T) {
	for _, test := range []struct {
		name     string
		newAuth  credentials
		requests int32
	}{
		{"unchanged", credentials{accessToken: "initial-token", accountID: "account"}, 1},
		{"switched account", credentials{accessToken: "refreshed-token", accountID: "other-account"}, 1},
		{"refreshed", credentials{accessToken: "refreshed-token", accountID: "account"}, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := requests.Add(1)
				wantToken := "Bearer initial-token"
				if attempt > 1 {
					wantToken = "Bearer refreshed-token"
				}
				if r.Header.Get("Authorization") != wantToken || r.Header.Get("ChatGPT-Account-ID") != "account" {
					t.Error("request used unexpected credentials")
				}
				if attempt == 1 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				fmt.Fprintf(w, `{"id":%q,"mapping":{}}`, firstID)
			}))
			t.Cleanup(server.Close)
			client := newChatClient(credentials{accessToken: "initial-token", accountID: "account"})
			client.origin = server.URL
			client.http.Transport = server.Client().Transport
			var reloads int
			client.reloadAuth = func() (credentials, error) {
				reloads++
				return test.newAuth, nil
			}
			_, err := client.view(context.Background(), firstID)
			if test.requests == 1 {
				var httpErr *chatHTTPError
				if !errors.As(err, &httpErr) || httpErr.status != http.StatusUnauthorized {
					t.Errorf("expected HTTP 401, got %v", err)
				}
			} else if err != nil {
				t.Error(err)
			}
			if reloads != 1 || requests.Load() != test.requests {
				t.Errorf("got %d reloads and %d requests", reloads, requests.Load())
			}
		})
	}
}

func TestListRejectsRepeatedFinalPage(t *testing.T) {
	var requests atomic.Int32
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		query := r.URL.Query()
		if query.Get("is_archived") != "false" || (query.Get("offset") != "0" && query.Get("offset") != "1") {
			t.Errorf("unexpected list request %s", r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"items":[{"id":%q}],"total":2}`, firstID)
	})
	rows, err := client.list(context.Background())
	if err == nil || !strings.Contains(err.Error(), "repeated conversation page") || len(rows) != 0 || requests.Load() != 2 {
		t.Fatalf("reported success or partial results after a repeated final page: %v, %v", rows, err)
	}
}

func TestListRejectsOverlappingPagesThatLeaveMissingConversations(t *testing.T) {
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "0":
			fmt.Fprintf(w, `{"items":[{"id":%q}],"total":3}`, firstID)
		case "1":
			fmt.Fprintf(w, `{"items":[{"id":%q},{"id":%q}],"total":3}`, firstID, secondID)
		default:
			t.Errorf("unexpected list request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	rows, err := client.list(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fewer distinct conversations") || len(rows) != 0 {
		t.Fatalf("reported success or partial results after overlapping pages: %v, %v", rows, err)
	}
}

func TestListPaginatesUsingAdvertisedLimitWithoutTotal(t *testing.T) {
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if query.Get("is_archived") == "true" || query.Get("offset") == "2" {
			fmt.Fprint(w, `{"items":[],"limit":1}`)
			return
		}
		switch query.Get("offset") {
		case "0":
			fmt.Fprintf(w, `{"items":[{"id":%q}],"limit":1}`, firstID)
		case "1":
			fmt.Fprintf(w, `{"items":[{"id":%q}],"limit":1}`, secondID)
		default:
			t.Errorf("unexpected list request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	rows, err := client.list(context.Background())
	if err != nil || len(rows) != 2 || rows[0].id != firstID || rows[1].id != secondID {
		t.Fatalf("expected both pages before the empty page, got %v (%v)", rows, err)
	}
}

func TestExportResumeSkipsCompletedConversation(t *testing.T) {
	prior := fmt.Sprintf("{\"id\":%q,\"mapping\":{}}\n", firstID)
	path := filepath.Join(t.TempDir(), "history.jsonl")
	if err := os.WriteFile(path, []byte(prior), 0o600); err != nil {
		t.Fatal(err)
	}
	client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/conversations":
			if r.URL.Query().Get("is_archived") == "true" {
				fmt.Fprint(w, `{"items":[]}`)
				return
			}
			fmt.Fprintf(w, `{"items":[{"id":%q},{"id":%q}]}`, firstID, secondID)
		case "/backend-api/conversation/" + secondID:
			fmt.Fprintf(w, `{"id":%q,"mapping":{}}`, secondID)
		default:
			t.Errorf("resume fetched an unexpected detail: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	var output bytes.Buffer
	err := run(context.Background(), []string{"export", "--resume-from", path}, &output, func() (*chatClient, error) {
		return client, nil
	})
	if want := prior + fmt.Sprintf("{\"id\":%q,\"mapping\":{}}\n", secondID); err != nil || output.String() != want {
		t.Fatalf("expected reused and pending conversations in output, got %s (%v)", output.String(), err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != prior {
		t.Fatalf("reading the resume file modified it: %v", err)
	}
}

func TestExportContinuesAfterUnavailableConversation(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone, http.StatusOK} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			client := chatTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/backend-api/conversations":
					if r.URL.Query().Get("is_archived") == "true" {
						fmt.Fprint(w, `{"items":[]}`)
						return
					}
					fmt.Fprintf(w, `{"items":[{"id":%q},{"id":%q}]}`, firstID, secondID)
				case "/backend-api/conversation/" + firstID:
					if status == http.StatusOK {
						w.Header().Set("Content-Length", fmt.Sprint(maxResponseBytes+1))
					}
					w.WriteHeader(status)
				case "/backend-api/conversation/" + secondID:
					fmt.Fprintf(w, `{"id":%q,"mapping":{}}`, secondID)
				default:
					t.Errorf("export fetched an unexpected detail: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			})
			var output bytes.Buffer
			err := run(context.Background(), []string{"export"}, &output, func() (*chatClient, error) {
				return client, nil
			})
			if err == nil || !strings.Contains(err.Error(), firstID) {
				t.Fatalf("expected export to report missing conversation, got %v", err)
			}
			if want := fmt.Sprintf("{\"id\":%q,\"mapping\":{}}\n", secondID); output.String() != want {
				t.Fatalf("export lost the conversation after the missing one: %s", output.String())
			}
		})
	}
}
