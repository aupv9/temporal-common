package codec_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/converter"

	"github.com/aupv9/temporal-common/codec"
)

const uiOrigin = "https://temporal-ui.example.com"

// newCodecServer returns a codec server that accepts the UI origin and the
// bearer token "secret", plus a counter of Authorize calls.
func newCodecServer(t *testing.T) (http.Handler, *int, converter.PayloadCodec) {
	t.Helper()
	encryption := codec.NewEncryptionCodec(provider(t, "k1", map[string][]byte{"k1": newKey(t)}))
	calls := 0
	h := codec.NewCodecServer(codec.CodecServerOptions{
		AllowedOrigins: []string{uiOrigin},
		Authorize: func(r *http.Request) error {
			calls++
			if r.Header.Get("Authorization") != "Bearer secret" {
				return errors.New("bad token")
			}
			return nil
		},
	}, encryption)
	return h, &calls, encryption
}

func preflight(origin string) *http.Request {
	r := httptest.NewRequest(http.MethodOptions, "/codec/decode", nil)
	r.Header.Set("Origin", origin)
	r.Header.Set("Access-Control-Request-Method", "POST")
	r.Header.Set("Access-Control-Request-Headers", "authorization,content-type,x-namespace")
	return r
}

func TestCodecServer_PreflightFromAllowedOrigin(t *testing.T) {
	h, calls, _ := newCodecServer(t)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, preflight(uiOrigin))

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, uiOrigin, rec.Header().Get("Access-Control-Allow-Origin"))
	assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
	assert.Contains(t, rec.Header().Get("Access-Control-Allow-Methods"), "POST")
	for _, hdr := range []string{"Authorization", "Content-Type", "X-Namespace"} {
		assert.Contains(t, rec.Header().Get("Access-Control-Allow-Headers"), hdr)
	}
	assert.Zero(t, *calls, "preflight carries no credentials, so it is not authorized")
}

func TestCodecServer_RejectsOtherOrigins(t *testing.T) {
	h, _, _ := newCodecServer(t)

	for _, r := range []*http.Request{
		preflight("https://evil.example.com"),
		withHeaders(httptest.NewRequest(http.MethodPost, "/codec/decode", strings.NewReader(`{"payloads":[]}`)),
			"Origin", "https://evil.example.com", "Authorization", "Bearer secret"),
		preflight("https://temporal-ui.example.com:8443"), // different port, different origin
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s", r.Method, r.Header.Get("Origin"))
		assert.Empty(t, rec.Header().Get("Access-Control-Allow-Origin"))
	}
}

func TestCodecServer_RequiresAuthorization(t *testing.T) {
	h, calls, _ := newCodecServer(t)

	for _, token := range []string{"", "Bearer wrong"} {
		r := withHeaders(httptest.NewRequest(http.MethodPost, "/codec/decode", strings.NewReader(`{"payloads":[]}`)),
			"Origin", uiOrigin, "Authorization", token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.NotContains(t, rec.Body.String(), "bad token", "the reason is not leaked")
	}
	assert.Equal(t, 2, *calls)
}

// The UI (browser, with Origin) and the CLI (no Origin) both decode through
// the server once authorized.
func TestCodecServer_RoundTrip(t *testing.T) {
	h, _, encryption := newCodecServer(t)
	srv := httptest.NewServer(http.StripPrefix("/codec", h))
	defer srv.Close()
	local := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), encryption)
	p := encode(t, local, "card 4111")

	for name, headers := range map[string][]string{
		"browser": {"Origin", uiOrigin, "Authorization", "Bearer secret", "X-Namespace", "default"},
		"cli":     {"Authorization", "Bearer secret"},
	} {
		t.Run(name, func(t *testing.T) {
			var sawCORS string
			remote := converter.NewRemotePayloadCodec(converter.RemotePayloadCodecOptions{
				Endpoint: srv.URL + "/codec",
				ModifyRequest: func(r *http.Request) error {
					withHeaders(r, headers...)
					return nil
				},
				Client: http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					resp, err := http.DefaultTransport.RoundTrip(r)
					if err == nil {
						sawCORS = resp.Header.Get("Access-Control-Allow-Origin")
					}
					return resp, err
				})},
			})
			dc := converter.NewCodecDataConverter(converter.GetDefaultDataConverter(), remote)

			var got string
			require.NoError(t, dc.FromPayload(p, &got))
			assert.Equal(t, "card 4111", got)
			if name == "browser" {
				assert.Equal(t, uiOrigin, sawCORS)
			} else {
				assert.Empty(t, sawCORS)
			}
		})
	}
}

func withHeaders(r *http.Request, kv ...string) *http.Request {
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			r.Header.Set(kv[i], kv[i+1])
		}
	}
	return r
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
