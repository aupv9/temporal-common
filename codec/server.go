package codec

import (
	"net/http"
	"slices"

	"go.temporal.io/sdk/converter"
)

// CodecServerOptions configures NewCodecServer.
type CodecServerOptions struct {
	// AllowedOrigins lists the browser origins allowed to call the codec
	// server, e.g. "https://cloud.temporal.io" or "http://localhost:8233"
	// (the dev server UI). The Temporal Web UI calls the codec server from
	// the browser, so its origin must be listed. Origins are matched exactly
	// (scheme, host and port). Requests from any other origin are rejected;
	// requests without an Origin header (CLI, workers, server-side callers)
	// are allowed. Empty: browsers cannot use the codec server.
	AllowedOrigins []string

	// Authorize, if set, is called before every encode/decode request;
	// returning an error rejects it with 401 Unauthorized. Check the access
	// token the UI forwards in the Authorization header (enable "Pass access
	// token" in the UI's codec settings) and, if needed, the namespace in the
	// X-Namespace header. CORS preflight requests are answered without
	// calling it, because browsers send them without credentials.
	Authorize func(r *http.Request) error
}

// corsAllowedHeaders are the request headers the Temporal Web UI sends to a
// codec server.
const corsAllowedHeaders = "Authorization, Content-Type, X-Namespace"

// NewCodecServer serves the Temporal codec-server protocol (POST /encode and
// POST /decode, under any path prefix) with CORS for the Temporal Web UI and
// an optional authorization hook. Serve it over TLS:
//
//	keys, _ := temporalcommon.NewStaticKeyProvider("k1", keyMap)
//	http.Handle("/codec/", temporalcommon.NewCodecServer(temporalcommon.CodecServerOptions{
//	    AllowedOrigins: []string{"https://temporal-ui.example.com"},
//	    Authorize:      checkBearerToken,
//	}, temporalcommon.NewEncryptionCodec(keys)))
//
// In the Web UI, set the codec endpoint to the server's URL (here
// https://codec.example.com/codec), and enable "Include cross-origin
// credentials" if Authorize relies on cookies.
func NewCodecServer(opts CodecServerOptions, codecs ...converter.PayloadCodec) http.Handler {
	next := converter.NewPayloadCodecHTTPHandler(codecs...)
	origins := slices.Clone(opts.AllowedOrigins)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		if origin := r.Header.Get("Origin"); origin != "" {
			if !slices.Contains(origins, origin) {
				http.Error(w, "origin not allowed", http.StatusForbidden)
				return
			}
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
				h.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if opts.Authorize != nil {
			if err := opts.Authorize(r); err != nil {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
