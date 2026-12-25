package api

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	gm "google.golang.org/api/gmail/v1"
)

func TestApplyLabelsMessageChecks(t *testing.T) {
	for _, mode := range []string{"batch", "missing", "truncated", "skip"} {
		t.Run(mode, func(t *testing.T) {
			batches, mutations := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/labels"):
					fmt.Fprint(w, `{"labels":[{"id":"label1","name":"test"}]}`)
				case r.URL.Path == "/batch/gmail/v1":
					batches++
					_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
					requestBody, _ := io.ReadAll(r.Body)
					reader := multipart.NewReader(bytes.NewReader(requestBody), params["boundary"])
					writer := multipart.NewWriter(w)
					w.Header().Set("Content-Type", "multipart/mixed; boundary="+writer.Boundary())
					count := 0
					for {
						part, err := reader.NextPart()
						if err == io.EOF {
							break
						}
						if err != nil {
							t.Error(err)
							break
						}
						req, err := http.ReadRequest(bufio.NewReader(part))
						if err != nil {
							t.Error(err)
							break
						}
						if req.URL.Query().Get("format") != "minimal" {
							t.Error("missing minimal format")
						}
						count++
						if mode == "truncated" {
							continue
						}
						out, _ := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/http"}})
						status := "200 OK"
						if mode == "missing" && count == 2 {
							status = "404 Not Found"
						}
						fmt.Fprintf(out, "HTTP/1.1 %s\r\nContent-Type: application/json\r\n\r\n{}", status)
					}
					if count > 50 {
						t.Errorf("batch too large: %d", count)
					}
					writer.Close()
				case strings.HasSuffix(r.URL.Path, "/messages/batchModify"):
					mutations++
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			srv, _ := gm.New(server.Client())
			srv.BasePath = server.URL + "/gmail/v1/"
			helper := NewMsgHelper("me", srv, false, server.Client())
			helper.SkipMessageChecks = mode == "skip"
			ids := make([]string, 51)
			for i := range ids {
				ids[i] = fmt.Sprint(i)
			}
			err := helper.ApplyLabelsByIdIter(SizedMessageIdIteratorFromIds(ids), LabelsFromLabelNames([]string{"test"}), nil)
			failed := mode == "missing" || mode == "truncated"
			if (err != nil) != failed {
				t.Fatalf("error = %v", err)
			}
			if failed && mutations != 0 {
				t.Fatal("mutated after failed check")
			}
			if !failed && mutations != 1 {
				t.Fatalf("mutations = %d", mutations)
			}
			if mode == "skip" && batches != 0 {
				t.Fatal("skip performed checks")
			}
			if mode == "batch" && batches != 2 {
				t.Fatalf("batches = %d", batches)
			}
		})
	}
}

func stubRateLimitSleep(t *testing.T) *[]time.Duration {
	t.Helper()
	oldSleep := rateLimitSleep
	var sleeps []time.Duration
	rateLimitSleep = func(d time.Duration) { sleeps = append(sleeps, d) }
	t.Cleanup(func() { rateLimitSleep = oldSleep })
	return &sleeps
}

func readBatchMessageIDs(t *testing.T, r *http.Request) []string {
	t.Helper()
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		t.Error(err)
		return nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return nil
	}
	reader := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	const prefix = "/gmail/v1/users/me/messages/"
	var ids []string
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Error(err)
			return nil
		}
		req, err := http.ReadRequest(bufio.NewReader(part))
		if err != nil {
			t.Error(err)
			return nil
		}
		if !strings.HasPrefix(req.URL.Path, prefix) {
			t.Errorf("unexpected batch request path %s", req.URL.Path)
			return nil
		}
		ids = append(ids, strings.TrimPrefix(req.URL.Path, prefix))
	}
	return ids
}

func writeBatchResponse(t *testing.T, w http.ResponseWriter, count int, status string) {
	t.Helper()
	writer := multipart.NewWriter(w)
	w.Header().Set("Content-Type", "multipart/mixed; boundary="+writer.Boundary())
	for i := 0; i < count; i++ {
		out, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/http"}})
		if err != nil {
			t.Error(err)
			return
		}
		fmt.Fprintf(out, "HTTP/1.1 %s\r\nContent-Type: application/json\r\n\r\n{}", status)
	}
	if err := writer.Close(); err != nil {
		t.Error(err)
	}
}

func TestApplyLabelsRetriesRateLimitedMessageChecks(t *testing.T) {
	for _, mode := range []string{"outer", "inner"} {
		t.Run(mode, func(t *testing.T) {
			sleeps := stubRateLimitSleep(t)
			const count = 51
			const batchLimit = 10
			rejected, mutations := 0, 0
			checked := make(map[string]bool)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/labels"):
					fmt.Fprint(w, `{"labels":[{"id":"label1","name":"test"}]}`)
				case r.URL.Path == "/batch/gmail/v1":
					ids := readBatchMessageIDs(t, r)
					if len(ids) > batchLimit {
						rejected++
						if mode == "outer" {
							w.Header().Set("Content-Type", "application/json")
							w.WriteHeader(http.StatusTooManyRequests)
							fmt.Fprint(w, `{"error":{"code":429,"message":"Too many concurrent requests for user."}}`)
						} else {
							writeBatchResponse(t, w, len(ids), "429 Too Many Requests")
						}
						return
					}
					for _, id := range ids {
						checked[id] = true
					}
					writeBatchResponse(t, w, len(ids), "200 OK")
				case strings.HasSuffix(r.URL.Path, "/messages/batchModify"):
					mutations++
					if len(checked) != count {
						t.Errorf("mutated after checking %d of %d messages", len(checked), count)
					}
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			srv, _ := gm.New(server.Client())
			srv.BasePath = server.URL + "/gmail/v1/"
			helper := NewMsgHelper("me", srv, false, server.Client())
			ids := make([]string, count)
			for i := range ids {
				ids[i] = fmt.Sprint(i)
			}
			err := helper.ApplyLabelsByIdIter(SizedMessageIdIteratorFromIds(ids), LabelsFromLabelNames([]string{"test"}), nil)
			if err != nil {
				t.Fatalf("ApplyLabelsByIdIter: %v", err)
			}
			if rejected == 0 {
				t.Fatal("expected a rate-limited batch")
			}
			if mutations != 1 {
				t.Fatalf("mutations = %d, want 1", mutations)
			}
			if len(checked) != count {
				t.Fatalf("checked %d messages, want %d", len(checked), count)
			}
			if len(*sleeps) == 0 || (*sleeps)[0] <= 0 {
				t.Fatalf("sleeps = %v, want positive rate-limit delay", *sleeps)
			}
		})
	}
}

func TestApplyLabelsStopsOnPersistentRateLimit(t *testing.T) {
	sleeps := stubRateLimitSleep(t)
	attempts, mutations := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/labels"):
			fmt.Fprint(w, `{"labels":[{"id":"label1","name":"test"}]}`)
		case r.URL.Path == "/batch/gmail/v1":
			readBatchMessageIDs(t, r)
			attempts++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":429,"message":"Too many concurrent requests for user."}}`)
		case strings.HasSuffix(r.URL.Path, "/messages/batchModify"):
			mutations++
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()
	srv, _ := gm.New(server.Client())
	srv.BasePath = server.URL + "/gmail/v1/"
	helper := NewMsgHelper("me", srv, false, server.Client())
	err := helper.ApplyLabelsByIdIter(SizedMessageIdIteratorFromIds([]string{"1"}), LabelsFromLabelNames([]string{"test"}), nil)
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Fatalf("error = %v, want 429", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}
	if len(*sleeps) != 3 {
		t.Fatalf("sleeps = %d, want 3", len(*sleeps))
	}
	if mutations != 0 {
		t.Fatalf("mutations = %d, want 0", mutations)
	}
}

func TestApplyLabelsRetriesOnlyRateLimitedBatchModify(t *testing.T) {
	for _, mode := range []string{"429", "persistent-429", "400"} {
		t.Run(mode, func(t *testing.T) {
			sleeps := stubRateLimitSleep(t)
			attempts := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/labels"):
					fmt.Fprint(w, `{"labels":[{"id":"label1","name":"test"}]}`)
				case strings.HasSuffix(r.URL.Path, "/messages/batchModify"):
					attempts++
					w.Header().Set("Content-Type", "application/json")
					status := http.StatusTooManyRequests
					message := "Too many concurrent requests for user."
					if mode == "400" {
						status = http.StatusBadRequest
						message = "bad request"
					}
					if mode == "429" && attempts > 1 {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					w.WriteHeader(status)
					fmt.Fprintf(w, `{"error":{"code":%d,"message":%q}}`, status, message)
				default:
					t.Errorf("unexpected request %s", r.URL)
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer server.Close()
			srv, _ := gm.New(server.Client())
			srv.BasePath = server.URL + "/gmail/v1/"
			helper := NewMsgHelper("me", srv, false, server.Client())
			helper.SkipMessageChecks = true
			err := helper.ApplyLabelsByIdIter(SizedMessageIdIteratorFromIds([]string{"1"}), LabelsFromLabelNames([]string{"test"}), nil)
			switch mode {
			case "429":
				if err != nil {
					t.Fatalf("ApplyLabelsByIdIter: %v", err)
				}
				if attempts != 2 {
					t.Fatalf("attempts = %d, want 2", attempts)
				}
				if len(*sleeps) != 1 {
					t.Fatalf("sleeps = %d, want 1", len(*sleeps))
				}
			case "persistent-429":
				if err == nil || !strings.Contains(err.Error(), "429") {
					t.Fatalf("error = %v, want 429", err)
				}
				if attempts != 4 {
					t.Fatalf("attempts = %d, want 4", attempts)
				}
				if len(*sleeps) != 3 {
					t.Fatalf("sleeps = %d, want 3", len(*sleeps))
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "400") {
					t.Fatalf("error = %v, want 400", err)
				}
				if attempts != 1 {
					t.Fatalf("attempts = %d, want 1", attempts)
				}
				if len(*sleeps) != 0 {
					t.Fatalf("sleeps = %d, want 0", len(*sleeps))
				}
			}
		})
	}
}
