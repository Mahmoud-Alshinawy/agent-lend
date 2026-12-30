package borrower

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionUsageCoverage(t *testing.T) {
	p := &LocalProxy{}
	relay := func(path, body string, code int) {
		p.relayResponse(httptest.NewRecorder(), &http.Response{
			Request:    httptest.NewRequest("POST", path, nil),
			StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)),
		})
	}
	relay("/v1/messages/count_tokens", `{"usage":{"input_tokens":5,"output_tokens":6}}`, 200)
	relay("/responses", `{"usage":{"input_tokens":10,"output_tokens":2}}`, 400)
	if s := p.Stats(); s.InputTokens != 0 || s.OutputTokens != 0 {
		t.Fatalf("metadata/error counted: %+v", s)
	}
	relay("/v1/messages", `{"usage":{"input_tokens":0,"output_tokens":0}}`, 200)
	relay("/responses", `{"usage":{"input_tokens":3}}`, 200)
	relay("/responses/compact", `{}`, 200)
	if s := p.Stats(); s.Generations != 3 || s.Complete != 1 || s.InputTokens != 3 || s.OutputTokens != 0 {
		t.Fatalf("coverage: %+v", s)
	}
}
