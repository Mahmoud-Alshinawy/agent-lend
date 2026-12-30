package proxypolicy

import (
	"encoding/json"
	"net/http"
	"strings"
)

const (
	WireGemini  Wire = "gemini"
	GeminiLite       = "gemini-3.1-flash-lite"
	GeminiFlash      = "gemini-3.6-flash"
	GeminiPro        = "gemini-3.1-pro-preview"
)

func GeminiPath(model string) string { return "/v1beta/models/" + model + ":streamGenerateContent" }

func GeminiUpstream() Upstream {
	u := Upstream{Agent: "agy", Provider: "gemini", Wire: WireGemini, Base: mustURL("https://generativelanguage.googleapis.com")}
	for _, m := range []string{GeminiLite, GeminiFlash, GeminiPro} {
		u.Routes = append(u.Routes, Route{Method: http.MethodPost, Path: GeminiPath(m), Query: []string{"alt"}, Model: true})
	}
	return u
}

// GeminiModel is used only on exact matched paths. Model selection never
// comes from a borrower-supplied body field or header.
func GeminiModel(path string) string {
	return strings.TrimSuffix(strings.TrimPrefix(path, "/v1beta/models/"), ":streamGenerateContent")
}

func geminiError(status int, message string) []byte {
	code := map[int]string{400: "INVALID_ARGUMENT", 401: "UNAUTHENTICATED", 403: "PERMISSION_DENIED", 429: "RESOURCE_EXHAUSTED", 503: "UNAVAILABLE"}[status]
	if code == "" {
		code = "UNKNOWN"
	}
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": status, "status": code, "message": message}})
	return b
}
