package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// useAuthWebhooks configures the primary auth webhook and its fallbacks for
// one test and forgets every outage the test recorded.
func useAuthWebhooks(t *testing.T, primary string, fallbacks ...string) {
	t.Helper()
	oldURL, oldFallbacks := AuthWebhookURL, AuthWebhookFallbackURLs
	AuthWebhookURL = mustParseUrl(t, primary)
	AuthWebhookFallbackURLs = nil
	for _, f := range fallbacks {
		AuthWebhookFallbackURLs = append(AuthWebhookFallbackURLs, mustParseUrl(t, f))
	}
	forgetAuthWebhookOutages()
	t.Cleanup(func() {
		AuthWebhookURL, AuthWebhookFallbackURLs = oldURL, oldFallbacks
		forgetAuthWebhookOutages()
	})
}

// countingAuthWebhook answers every ingest auth call with a canonical
// response for manifestID and counts the calls.
func countingAuthWebhook(t *testing.T, manifestID string, calls *atomic.Int32) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		require.NoError(t, json.NewEncoder(w).Encode(canonicalTestAuthResponse(manifestID)))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

// A silent replica of the auth webhook must not stop a gateway from taking new
// streams while another replica of the same webhook answers.
func TestHandlePushAuthorizesThroughFallbackWebhookWhenPrimaryGivesNoAnswer(t *testing.T) {
	closeTestIngestAuthIdleConnections(t)
	originalClient := ingestAuthHTTPClient
	ingestAuthHTTPClient = &http.Client{Timeout: 100 * time.Millisecond}
	t.Cleanup(func() { ingestAuthHTTPClient = originalClient })

	for _, outage := range []string{"closed", "hang", "500"} {
		t.Run(outage, func(t *testing.T) {
			var fallbackCalls atomic.Int32
			useAuthWebhooks(t, authWebhookOutcome(t, outage, nil), countingAuthWebhook(t, "failover", &fallbackCalls))

			s, cancel := setupServerWithCancel()
			defer serverCleanup(s)
			defer cancel()

			req := httptest.NewRequest(http.MethodPost, "/live/failover/0.ts", bytes.NewReader(validPushSegment(t)))
			req.RemoteAddr = "203.0.113.4:4000"
			setTestIngestHeader(t, req, "token")
			w := httptest.NewRecorder()
			s.HandlePush(w, req)

			// The stream is registered; the test server has no orchestrators,
			// so the segment itself may still end in "No sessions available".
			require.NotEqual(t, http.StatusForbidden, w.Code, "body=%s", w.Body.String())
			require.NotNil(t, s.rtmpConnections["failover"], "status=%d body=%s", w.Code, w.Body.String())
			require.Equal(t, int32(1), fallbackCalls.Load())
		})
	}
}

// A refusal is the webhook's decision about the stream, so another replica is
// never asked to overrule it.
func TestAuthWebhookRefusalIsNotRetriedOnFallback(t *testing.T) {
	closeTestIngestAuthIdleConnections(t)
	for _, refusal := range []string{"403", "401"} {
		t.Run(refusal, func(t *testing.T) {
			var fallbackCalls atomic.Int32
			useAuthWebhooks(t, authWebhookOutcome(t, refusal, nil), countingAuthWebhook(t, "refused", &fallbackCalls))

			_, err := authenticateIngestStream(AuthWebhookURL, "http://gateway/live/refused/0.ts",
				&ingestJobConfig{JobToken: "token"}, ingestSource{}, "203.0.113.4")
			require.Error(t, err)
			require.False(t, errors.Is(err, errAuthWebhookUnavailable), "err=%v", err)
			_, err = authenticateStream(AuthWebhookURL, "rtmp://gateway/live/refused", nil, "")
			require.Error(t, err)
			require.Equal(t, int32(0), fallbackCalls.Load())
		})
	}
}

// Every replica silent is still an outage, which the push answers with 503.
func TestAuthWebhookOutageOfEveryReplicaStaysUnavailable(t *testing.T) {
	closeTestIngestAuthIdleConnections(t)
	useAuthWebhooks(t, authWebhookOutcome(t, "closed", nil), authWebhookOutcome(t, "500", nil))

	_, err := authenticateIngestStream(AuthWebhookURL, "http://gateway/live/down/0.ts",
		&ingestJobConfig{JobToken: "token"}, ingestSource{}, "203.0.113.4")
	require.ErrorIs(t, err, errAuthWebhookUnavailable)
	_, err = authenticateStream(AuthWebhookURL, "rtmp://gateway/live/down", nil, "")
	require.ErrorIs(t, err, errAuthWebhookUnavailable)
}

// Once a replica gave no answer, the next streams ask the answering replica
// first instead of waiting out the silent one again, and the silent replica is
// asked first again once its outage is old.
func TestAuthWebhookTriesSilentReplicaLastUntilItsOutageIsOld(t *testing.T) {
	closeTestIngestAuthIdleConnections(t)
	var primaryCalls, fallbackCalls atomic.Int32
	var primaryDown atomic.Bool
	primaryDown.Store(true)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		primaryCalls.Add(1)
		if primaryDown.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		require.NoError(t, json.NewEncoder(w).Encode(canonicalTestAuthResponse("sticky")))
	}))
	t.Cleanup(primary.Close)
	useAuthWebhooks(t, primary.URL, countingAuthWebhook(t, "sticky", &fallbackCalls))

	auth := func() {
		t.Helper()
		_, err := authenticateIngestStream(AuthWebhookURL, "http://gateway/live/sticky/0.ts",
			&ingestJobConfig{JobToken: "token"}, ingestSource{}, "203.0.113.4")
		require.NoError(t, err)
	}
	auth()
	require.Equal(t, int32(1), primaryCalls.Load())
	require.Equal(t, int32(1), fallbackCalls.Load())

	auth()
	require.Equal(t, int32(1), primaryCalls.Load(), "a replica that just gave no answer is asked again before the answering one")
	require.Equal(t, int32(2), fallbackCalls.Load())

	primaryDown.Store(false)
	ageAuthWebhookOutage(t, mustParseUrl(t, primary.URL))
	auth()
	require.Equal(t, int32(2), primaryCalls.Load(), "the primary is not asked first once its outage is old")
	require.Equal(t, int32(2), fallbackCalls.Load())
}

// ageAuthWebhookOutage moves the recorded outage of u past its cooldown.
func ageAuthWebhookOutage(t *testing.T, u *url.URL) {
	t.Helper()
	authWebhookOutages.Lock()
	defer authWebhookOutages.Unlock()
	_, ok := authWebhookOutages.until[u.String()]
	require.True(t, ok, "no outage recorded for %s", u.Redacted())
	authWebhookOutages.until[u.String()] = time.Now().Add(-time.Second)
}
