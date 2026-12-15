package starter

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseAuthWebhookFallbackURLs(t *testing.T) {
	primary, err := url.Parse("http://foghorn:18008/webhooks/livepeer/auth")
	require.NoError(t, err)

	urls, err := parseAuthWebhookFallbackURLs(" http://foghorn-2:18018/webhooks/livepeer/auth,,"+
		"http://foghorn:18008/webhooks/livepeer/auth,https://foghorn-3/webhooks/livepeer/auth,"+
		"http://foghorn-2:18018/webhooks/livepeer/auth", primary)
	require.NoError(t, err)
	var got []string
	for _, u := range urls {
		got = append(got, u.String())
	}
	require.Equal(t, []string{
		"http://foghorn-2:18018/webhooks/livepeer/auth",
		"https://foghorn-3/webhooks/livepeer/auth",
	}, got)

	urls, err = parseAuthWebhookFallbackURLs("", nil)
	require.NoError(t, err)
	require.Empty(t, urls)

	_, err = parseAuthWebhookFallbackURLs("http://foghorn-2:18018/webhooks/livepeer/auth", nil)
	require.Error(t, err, "fallbacks without a primary")

	_, err = parseAuthWebhookFallbackURLs("ftp://foghorn-2/auth", primary)
	require.Error(t, err)
}
