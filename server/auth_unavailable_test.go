package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/livepeer/go-tools/drivers"
	"github.com/stretchr/testify/require"
)

// authWebhookOutcome starts an auth webhook that behaves as one table row and
// returns its URL. A refusal is an explicit 4xx; anything that leaves the
// gateway without an answer (5xx, a hang past the client timeout, a closed
// listener) is an outage of the webhook.
func authWebhookOutcome(t *testing.T, outcome string, accept func(w http.ResponseWriter)) string {
	t.Helper()
	if outcome == "closed" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())
		return "http://" + addr
	}
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch outcome {
		case "403":
			w.WriteHeader(http.StatusForbidden)
		case "401":
			w.WriteHeader(http.StatusUnauthorized)
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		case "hang":
			<-release
		case "accept":
			accept(w)
		}
	}))
	t.Cleanup(func() {
		close(release)
		ts.Close()
	})
	return ts.URL
}

var authWebhookOutcomeCases = []struct {
	outcome string
	want    int
}{
	{"403", http.StatusForbidden},
	{"401", http.StatusForbidden},
	{"500", http.StatusServiceUnavailable},
	{"hang", http.StatusServiceUnavailable},
	{"closed", http.StatusServiceUnavailable},
}

func TestHandlePushAnswersAuthWebhookOutageWith503AndRefusalWith403(t *testing.T) {
	closeTestIngestAuthIdleConnections(t)
	originalClient := ingestAuthHTTPClient
	ingestAuthHTTPClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { ingestAuthHTTPClient = originalClient })

	cases := append([]struct {
		outcome string
		want    int
	}{}, authWebhookOutcomeCases...)
	cases = append(cases, struct {
		outcome string
		want    int
	}{"accept", http.StatusOK})

	for _, tc := range cases {
		t.Run(tc.outcome, func(t *testing.T) {
			webhookURL := authWebhookOutcome(t, tc.outcome, func(w http.ResponseWriter) {
				require.NoError(t, json.NewEncoder(w).Encode(canonicalTestAuthResponse("outcome")))
			})
			oldURL := AuthWebhookURL
			AuthWebhookURL = mustParseUrl(t, webhookURL)
			defer func() { AuthWebhookURL = oldURL }()

			s, cancel := setupServerWithCancel()
			defer serverCleanup(s)
			defer cancel()

			req := httptest.NewRequest(http.MethodPost, "/live/outcome/0.ts", bytes.NewReader(validPushSegment(t)))
			req.RemoteAddr = "203.0.113.4:4000"
			setTestIngestHeader(t, req, "token")
			w := httptest.NewRecorder()
			s.HandlePush(w, req)

			if tc.outcome == "accept" {
				// The stream is registered; the test server has no orchestrators,
				// so the segment itself may still end in "No sessions available".
				require.NotEqual(t, http.StatusForbidden, w.Code)
				require.NotNil(t, s.rtmpConnections["outcome"])
				return
			}
			require.Equal(t, tc.want, w.Code, "body=%s", w.Body.String())
			require.Empty(t, s.rtmpConnections)
		})
	}
}

func TestAuthenticateStreamMarksOnlyWebhookOutageUnavailable(t *testing.T) {
	for _, tc := range authWebhookOutcomeCases {
		if tc.outcome == "hang" {
			continue
		}
		t.Run(tc.outcome, func(t *testing.T) {
			authURL := mustParseUrl(t, authWebhookOutcome(t, tc.outcome, nil))
			_, err := authenticateStream(authURL, "rtmp://gateway/live/stream", nil, "")
			require.Error(t, err)
			require.Equal(t, tc.want == http.StatusServiceUnavailable, errors.Is(err, errAuthWebhookUnavailable), "err=%v", err)
		})
	}
}

func TestAuthenticateStreamBoundsHangingWebhookAsUnavailable(t *testing.T) {
	originalClient := authWebhookHTTPClient
	authWebhookHTTPClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { authWebhookHTTPClient = originalClient })

	authURL := mustParseUrl(t, authWebhookOutcome(t, "hang", nil))
	done := make(chan error, 1)
	go func() {
		_, err := authenticateStream(authURL, "rtmp://gateway/live/stream", nil, "")
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
		require.ErrorIs(t, err, errAuthWebhookUnavailable)
	case <-time.After(2 * time.Second):
		t.Fatal("authenticateStream did not return within 2s for a hanging webhook")
	}
}

func TestRecordingsAnswersAuthWebhookOutageWith503AndRefusalWith403(t *testing.T) {
	drivers.Testing = true
	for _, tc := range authWebhookOutcomeCases {
		if tc.outcome == "hang" {
			continue
		}
		t.Run(tc.outcome, func(t *testing.T) {
			oldURL := AuthWebhookURL
			AuthWebhookURL = mustParseUrl(t, authWebhookOutcome(t, tc.outcome, nil))
			defer func() { AuthWebhookURL = oldURL }()

			s, cancel := setupServerWithCancel()
			defer serverCleanup(s)
			defer cancel()

			w := httptest.NewRecorder()
			s.HandleRecordings(w, httptest.NewRequest(http.MethodGet, "/recordings/outage/index.m3u8", nil))
			require.Equal(t, tc.want, w.Code)
		})
	}
}
