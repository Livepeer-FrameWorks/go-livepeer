package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/golang/glog"
	"github.com/livepeer/go-livepeer/monitor"
	"github.com/livepeer/lpms/ffmpeg"
)

const LIVERPEER_TRANSCODE_CONFIG_HEADER = "Livepeer-Transcode-Configuration"

const ingestAuthTimeout = 5 * time.Second

// errAuthWebhookUnavailable marks an auth webhook call that ended without an
// answer from the webhook: a transport error, a timeout, a cut response or a
// 5xx. Only an explicit non-5xx answer is a refusal of the stream; an outage is
// reported to the caller as retryable so a short webhook outage does not end
// the stream's transcoding.
var errAuthWebhookUnavailable = errors.New("auth webhook unavailable")

// authWebhookOutageCooldown is how long a webhook URL that gave no answer is
// asked after the other replicas instead of first.
const authWebhookOutageCooldown = 30 * time.Second

// authWebhookOutages records, per webhook URL, until when it is asked last.
var authWebhookOutages = struct {
	sync.Mutex
	until map[string]time.Time
}{until: map[string]time.Time{}}

func forgetAuthWebhookOutages() {
	authWebhookOutages.Lock()
	defer authWebhookOutages.Unlock()
	authWebhookOutages.until = map[string]time.Time{}
}

// authWebhookCandidates returns the webhook URLs to ask for authURL, in order.
// The configured AuthWebhookURL brings its AuthWebhookFallbackURLs, with every
// replica that gave no answer within the cooldown moved behind the others, so
// only the first stream after a replica went silent waits out its timeout.
// Any other URL is asked alone.
func authWebhookCandidates(authURL *url.URL) []*url.URL {
	if authURL != AuthWebhookURL || len(AuthWebhookFallbackURLs) == 0 {
		return []*url.URL{authURL}
	}
	now := time.Now()
	authWebhookOutages.Lock()
	defer authWebhookOutages.Unlock()
	answering := make([]*url.URL, 0, 1+len(AuthWebhookFallbackURLs))
	var silent []*url.URL
	for _, u := range append([]*url.URL{authURL}, AuthWebhookFallbackURLs...) {
		if authWebhookOutages.until[u.String()].After(now) {
			silent = append(silent, u)
		} else {
			answering = append(answering, u)
		}
	}
	return append(answering, silent...)
}

func recordAuthWebhookOutcome(u *url.URL, err error) {
	authWebhookOutages.Lock()
	defer authWebhookOutages.Unlock()
	if errors.Is(err, errAuthWebhookUnavailable) {
		authWebhookOutages.until[u.String()] = time.Now().Add(authWebhookOutageCooldown)
	} else {
		delete(authWebhookOutages.until, u.String())
	}
}

// withAuthWebhookFailover asks each candidate of authURL until one answers. An
// answer, a refusal included, is the webhook's decision and ends the search;
// only an outage moves on to the next replica.
func withAuthWebhookFailover[T any](authURL *url.URL, call func(*url.URL) (T, error)) (T, error) {
	candidates := authWebhookCandidates(authURL)
	var res T
	var err error
	for i, u := range candidates {
		res, err = call(u)
		recordAuthWebhookOutcome(u, err)
		if !errors.Is(err, errAuthWebhookUnavailable) {
			return res, err
		}
		if i+1 < len(candidates) {
			glog.Warningf("Auth webhook authURL=%s gave no answer, asking authURL=%s: %v", u.Redacted(), candidates[i+1].Redacted(), err)
		}
	}
	return res, err
}

func authWebhookUnavailable(err error) error {
	return fmt.Errorf("%w: %v", errAuthWebhookUnavailable, err)
}

// authWebhookStatusError classifies a non-200 webhook answer: a 5xx is an
// outage of the webhook, every other status is the webhook's refusal.
func authWebhookStatusError(status int, body []byte) error {
	err := fmt.Errorf("status=%d error=%s", status, string(body))
	if status >= http.StatusInternalServerError {
		return authWebhookUnavailable(err)
	}
	return err
}

var ingestAuthHTTPClient = &http.Client{
	Timeout: ingestAuthTimeout,
	Transport: &http.Transport{
		Proxy:                 nil,
		DisableKeepAlives:     true,
		DialContext:           (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ResponseHeaderTimeout: 3 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	},
}

// authWebhookHTTPClient bounds the legacy auth webhook call (RTMP publish and
// /recordings) with the same timeouts as the HTTP-ingest webhook, so a hanging
// webhook ends as an outage instead of holding the request open.
var authWebhookHTTPClient = ingestAuthHTTPClient

type authWebhookRequest struct {
	URL               string               `json:"url"`
	Profiles          []ffmpeg.JsonProfile `json:"profiles,omitempty"`
	ContentResolution string               `json:"contentResolution,omitempty"`
}

type ingestSource struct {
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	FPS         float64 `json:"fps"`
	Codec       string  `json:"codec"`
	PixelFormat string  `json:"pixelFormat"`
}

type ingestAuthRequest struct {
	URL      string               `json:"url"`
	Profiles []ffmpeg.JsonProfile `json:"profiles"`
	Source   ingestSource         `json:"source"`
	JobToken string               `json:"jobToken"`
	RemoteIP string               `json:"remoteIP"`
}

// ingestAuthResponse deliberately contains no storage, session, preset or
// reinitialization fields. Foghorn is authoritative for this complete contract.
type ingestAuthResponse struct {
	ManifestID           string               `json:"manifestID"`
	TenantID             string               `json:"tenantID"`
	StreamID             string               `json:"streamID"`
	Profiles             []ffmpeg.JsonProfile `json:"profiles"`
	Workload             string               `json:"workload"`
	DeadlineMs           int                  `json:"deadlineMs"`
	MinSpeed             float64              `json:"minSpeed"`
	AuthorizedEdgeNodeID string               `json:"authorizedEdgeNodeID"`
	SpecDigest           string               `json:"specDigest"`
}

func authenticateIngestStream(authURL *url.URL, incomingRequestURL string, cfg *ingestJobConfig, source ingestSource, remoteIP string) (*ingestAuthResponse, error) {
	if authURL == nil {
		return nil, errors.New("ingest auth webhook is not configured")
	}
	if cfg == nil || cfg.JobToken == "" {
		return nil, errors.New("missing jobToken")
	}
	remoteAddr, err := netip.ParseAddr(remoteIP)
	if err != nil {
		return nil, fmt.Errorf("invalid remoteIP: %w", err)
	}
	remoteIP = remoteAddr.Unmap().String()
	started := time.Now()

	profiles := cfg.Profiles
	if profiles == nil {
		profiles = []ffmpeg.JsonProfile{}
	}
	req := ingestAuthRequest{
		URL:      incomingRequestURL,
		Profiles: profiles,
		Source:   source,
		JobToken: cfg.JobToken,
		RemoteIP: remoteIP,
	}
	jsonValue, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return withAuthWebhookFailover(authURL, func(u *url.URL) (*ingestAuthResponse, error) {
		return askIngestAuthWebhook(u, incomingRequestURL, jsonValue, started)
	})
}

func askIngestAuthWebhook(authURL *url.URL, incomingRequestURL string, jsonValue []byte, started time.Time) (*ingestAuthResponse, error) {
	httpReq, err := http.NewRequest(http.MethodPost, authURL.String(), bytes.NewReader(jsonValue))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := ingestAuthHTTPClient.Do(httpReq)
	if err != nil {
		return nil, authWebhookUnavailable(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		rbody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxIngestAuthBody+1))
		if readErr != nil {
			return nil, authWebhookUnavailable(readErr)
		}
		return nil, authWebhookStatusError(resp.StatusCode, rbody)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxIngestAuthBody+1))
	if err != nil {
		return nil, authWebhookUnavailable(err)
	}
	if len(body) > maxIngestAuthBody {
		return nil, fmt.Errorf("ingest auth response exceeds %d bytes", maxIngestAuthBody)
	}
	if len(body) == 0 {
		return nil, errors.New("empty ingest auth response")
	}
	var authResp ingestAuthResponse
	if err := decodeStrictJSONObject(body, ingestAuthResponseKeys, &authResp); err != nil {
		return nil, fmt.Errorf("invalid ingest auth response: %w", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("invalid ingest auth response: %w", err)
	}
	for key := range ingestAuthResponseKeys {
		if _, ok := fields[key]; !ok {
			return nil, fmt.Errorf("invalid ingest auth response: missing field %q", key)
		}
	}
	if authResp.ManifestID == "" || authResp.TenantID == "" || authResp.StreamID == "" ||
		authResp.Workload == "" || authResp.AuthorizedEdgeNodeID == "" || authResp.SpecDigest == "" {
		return nil, errors.New("incomplete ingest auth identity")
	}
	if len(authResp.Profiles) == 0 {
		return nil, errors.New("empty canonical profiles")
	}
	if err := validateIngestControls(authResp.Profiles, authResp.Workload, authResp.DeadlineMs, authResp.MinSpeed); err != nil {
		return nil, fmt.Errorf("invalid canonical ingest controls: %w", err)
	}

	took := time.Since(started)
	glog.Infof("Stream authentication for authURL=%s url=%s dur=%s", authURL, incomingRequestURL, took)
	if monitor.Enabled {
		monitor.AuthWebhookFinished(took)
	}
	return &authResp, nil
}

// Call a webhook URL, passing the request URL and Mist-provided transcode
// context. The webhook is the single authority that accepts or rejects profiles.
func authenticateStream(authURL *url.URL, incomingRequestURL string, transcodeConfig *authWebhookResponse, contentResolution string) (*authWebhookResponse, error) {
	if authURL == nil {
		return nil, nil
	}
	started := time.Now()

	req := authWebhookRequest{
		URL:               incomingRequestURL,
		ContentResolution: contentResolution,
	}
	if transcodeConfig != nil && len(transcodeConfig.Profiles) > 0 {
		req.Profiles = transcodeConfig.Profiles
	}
	jsonValue, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return withAuthWebhookFailover(authURL, func(u *url.URL) (*authWebhookResponse, error) {
		return askAuthWebhook(u, incomingRequestURL, jsonValue, started)
	})
}

func askAuthWebhook(authURL *url.URL, incomingRequestURL string, jsonValue []byte, started time.Time) (*authWebhookResponse, error) {
	resp, err := authWebhookHTTPClient.Post(authURL.String(), "application/json", bytes.NewReader(jsonValue))
	if err != nil {
		return nil, authWebhookUnavailable(err)
	}

	rbody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, authWebhookUnavailable(err)
	}
	if resp.StatusCode != 200 {
		return nil, authWebhookStatusError(resp.StatusCode, rbody)
	}
	if len(rbody) == 0 {
		return nil, nil
	}

	var authResp authWebhookResponse
	if err = json.Unmarshal(rbody, &authResp); err != nil {
		return nil, err
	}
	if authResp.ManifestID == "" {
		return nil, errors.New("empty manifest id not allowed")
	}

	took := time.Since(started)
	glog.Infof("Stream authentication for authURL=%s url=%s dur=%s", authURL, incomingRequestURL, took)
	if monitor.Enabled {
		monitor.AuthWebhookFinished(took)
	}

	return &authResp, nil
}

// Compare two sets of profiles. Since there's no deep equality method in Go,
// we marshal to JSON and compare the resulting strings
func (a authWebhookResponse) areProfilesEqual(b authWebhookResponse) bool {
	// Return quickly in simple cases without trying to marshal JSON
	if len(a.Profiles) != len(b.Profiles) {
		return false
	}
	if len(a.Profiles) == 0 {
		return true
	}

	profilesA, err := json.Marshal(a.Profiles)
	if err != nil {
		return false
	}

	profilesB, err := json.Marshal(b.Profiles)
	if err != nil {
		return false
	}

	return string(profilesA) == string(profilesB)
}

type AIAuthRequest struct {
	// Stream name or stream key
	Stream    string `json:"stream"`
	StreamKey string `json:"stream_key"`

	// Stream type, eg RTMP or WHIP
	Type string `json:"type"`

	// Query parameters that came with the stream, if any
	QueryParams string `json:"query_params,omitempty"`

	// Gateway host
	GatewayHost string `json:"gateway_host"`
	WhepURL     string `json:"whep_url"`
	StatusURL   string `json:"status_url"`
	UpdateURL   string `json:"update_url"`
}

// Contains the configuration parameters for this AI job
type AIAuthResponse struct {
	// Where to send the output video
	RTMPOutputURL string `json:"rtmp_output_url"`

	// Name of the pipeline to run
	Pipeline string `json:"pipeline"`

	// ID of the pipeline to run
	PipelineID string `json:"pipeline_id"`

	// ID of the stream
	StreamID string `json:"stream_id"`

	// Parameters for the pipeline
	PipelineParams json.RawMessage        `json:"pipeline_parameters"`
	paramsMap      map[string]interface{} // unmarshaled params
}

func authenticateAIStream(authURL *url.URL, apiKey string, req AIAuthRequest) (*AIAuthResponse, error) {
	req.StreamKey = req.Stream
	if authURL == nil {
		return nil, fmt.Errorf("No auth URL configured")
	}
	started := time.Now()

	jsonValue, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}

	request, err := http.NewRequest("POST", authURL.String(), bytes.NewBuffer(jsonValue))
	if err != nil {
		return nil, err
	}

	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("x-api-key", apiKey)
	request.Header.Set("Authorization", apiKey)

	resp, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}

	rbody, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("status=%d error=%s", resp.StatusCode, string(rbody))
	}

	took := time.Since(started)
	glog.Infof("AI Stream authentication for authURL=%s stream=%s dur=%s", authURL, req.Stream, took)
	if monitor.Enabled {
		monitor.AuthWebhookFinished(took)
	}

	var authResp AIAuthResponse
	if err := json.Unmarshal(rbody, &authResp); err != nil {
		return nil, err
	}
	if len(authResp.PipelineParams) > 0 {
		if err := json.Unmarshal([]byte(authResp.PipelineParams), &authResp.paramsMap); err != nil {
			return nil, err
		}
	}

	return &authResp, nil
}
