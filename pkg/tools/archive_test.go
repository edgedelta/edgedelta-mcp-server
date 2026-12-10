package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
)

func TestGetArchiveLogSearchTool(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	from, to := now.Add(-30*time.Minute).Format(time.RFC3339), now.Format(time.RFC3339)
	args := func(over map[string]any) map[string]any {
		a := map[string]any{"tags": []any{"prod"}, "from": from, "to": to, "thread_id": "th-1"}
		for k, v := range over {
			if v == nil {
				delete(a, k)
				continue
			}
			a[k] = v
		}
		return a
	}
	const okBody = `{"items":[{"timestamp":"2026-12-10T10:00:00Z","severity_text":"ERROR","body":"boom","resource":{"service.name":"api"},"attributes":{"k":"v"},"trace_id":"t1"},{"timestamp":"2026-12-10T10:01:00Z","severity_text":"ERROR","body":"boom","resource":{"service.name":"api"}}],"stats":{"complete":true,"absence_established":false,"matched":2,"matched_exact":true,"unsearched":[]},"sources":[{"conf":"c1","tag":"prod"}]}`
	const absentBody = `{"items":[],"stats":{"complete":true,"absence_established":true,"matched":0,"matched_exact":true,"unsearched":[]},"sources":[{"conf":"c1","tag":"prod"}]}`
	const partialBody = `{"items":[],"stats":{"complete":false,"absence_established":false,"matched":0,"matched_exact":false,"unsearched":[{"from":"2026-12-10T10:20:00Z","to":"2026-12-10T10:30:00Z"}]},"sources":[{"conf":"c1","tag":"prod"}],"message":"at least 0 matches"}`
	longText, longAttr := strings.Repeat("b", 5000), strings.Repeat("a", 1000)
	longBody := `{"items":[{"timestamp":"2026-12-10T10:00:00Z","severity_text":"INFO","body":"` + longText + `","resource":{},"attributes":{"k":"` + longAttr + `"}}],"stats":{"complete":true,"matched":1,"matched_exact":true},"sources":[]}`
	// Error and success structuredContent both pass the endpoint's keys through, so the schema must stay open.
	var schema struct {
		Required   []string `json:"required"`
		Additional *bool    `json:"additionalProperties"`
		Properties struct {
			Outcome struct {
				Enum []string `json:"enum"`
			} `json:"outcome"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(archiveOutputSchema), &schema); err != nil {
		t.Fatalf("output schema: got err: %v, want: nil", err)
	}
	if diff := cmp.Diff([]string{"outcome"}, schema.Required); diff != "" {
		t.Errorf("output schema required mismatch: (-want, +got): %v", diff)
	}
	if schema.Additional != nil && !*schema.Additional {
		t.Errorf("output schema additionalProperties: got: false, want: open")
	}
	outcomes := make(map[string]bool)
	for _, o := range schema.Properties.Outcome.Enum {
		outcomes[o] = true
	}
	const unlandedBody = `{"items":[],"stats":{"complete":true,"absence_established":false,"matched":0,"matched_exact":true,"unsearched":[],"unlanded_tags":["prod"]},"sources":[{"conf":"c1","tag":"prod"}]}`

	tests := []struct {
		desc         string
		args         map[string]any
		wantNoThread bool
		status       int
		body         string
		wantCalled   bool
		wantQuery    url.Values
		wantThread   string
		wantIsError  bool
		wantOutcome  string
		wantSkipped  []any
		wantText     []string
		notText      []string
	}{
		{
			desc:        "rows are ok, grouped, and sent with defaults",
			args:        args(map[string]any{"org_id": "other-org"}),
			status:      http.StatusOK,
			body:        okBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "from": {from}, "to": {to}, "limit": {"20"}, "order": {"desc"}},
			wantThread:  "th-1",
			wantOutcome: ArchiveOutcomeOK,
			wantText:    []string{"in c1/prod", "Matched 2, showing 2 (desc).", "ERROR api boom [x2, 2026-12-10T10:00:00Z..2026-12-10T10:01:00Z]"},
			notText:     []string{"No matching logs", "lookback", "facet"},
		},
		{
			desc:        "tags are split, trimmed and deduped before the cap, and the rest reported",
			args:        args(map[string]any{"tags": []any{"a, b", "b", " c ,d,e,f,g,h,i,j", "k", "l"}, "query": "error", "limit": 5.7, "order": "ASC"}),
			status:      http.StatusOK,
			body:        okBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"a", "b", "c", "d", "e", "f", "g", "h", "i", "j"}, "query": {"error"}, "from": {from}, "to": {to}, "limit": {"5"}, "order": {"asc"}},
			wantThread:  "th-1",
			wantOutcome: ArchiveOutcomeOK,
			wantSkipped: []any{"k", "l"},
			wantText:    []string{"Not searched: tags k, l (at most 10 per search)"},
		},
		{
			desc:        "a comma-separated string is accepted as tags",
			args:        args(map[string]any{"tags": "x, y,x"}),
			status:      http.StatusOK,
			body:        okBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"x", "y"}, "from": {from}, "to": {to}, "limit": {"20"}, "order": {"desc"}},
			wantThread:  "th-1",
			wantOutcome: ArchiveOutcomeOK,
		},
		{
			desc:        "established absence is no_match",
			args:        args(map[string]any{"query": "severity_text:ERROR"}),
			status:      http.StatusOK,
			body:        absentBody,
			wantCalled:  true,
			wantOutcome: ArchiveOutcomeNoMatch,
			wantText:    []string{`No matching logs in ` + from + ` to ` + to + ` for query "severity_text:ERROR".`},
		},
		{
			desc:        "a partial read is incomplete and names the unsearched window",
			args:        args(nil),
			status:      http.StatusOK,
			body:        partialBody,
			wantCalled:  true,
			wantOutcome: ArchiveOutcomeIncomplete,
			wantText:    []string{"window not fully searched; results may not be the newest.", "Not searched: 2026-12-10T10:20:00Z to 2026-12-10T10:30:00Z; absence not established."},
			notText:     []string{"No matching logs"},
		},
		{
			desc:        "unlanded tags are incomplete and never claim absence",
			args:        args(nil),
			status:      http.StatusOK,
			body:        unlandedBody,
			wantCalled:  true,
			wantOutcome: ArchiveOutcomeIncomplete,
			wantText:    []string{"no archived files after " + to + " yet for tag prod, so absence not established", archiveRecentLines},
			notText:     []string{"No matching logs"},
		},
		{
			desc:        "an unreadable 200 is other",
			args:        args(nil),
			status:      http.StatusOK,
			body:        `{"nope":1}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeOther,
			wantText:    []string{"unreadable"},
		},
		{
			desc:        "unknown_source",
			args:        args(nil),
			status:      http.StatusBadRequest,
			body:        `{"code":"unknown_source","message":"no pipeline has tag: prod","next_step":"pass the ed.tag of the alert or resource"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeUnknownSource,
			wantText:    []string{`failed to search archived logs, status code 400: {"code":"unknown_source"`, "Next step: pass the ed.tag"},
		},
		{
			desc:        "invalid_query is rejected",
			args:        args(nil),
			status:      http.StatusBadRequest,
			body:        `{"code":"invalid_query","message":"bad cql","next_step":"fix the CQL query"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
		},
		{
			desc:        "busy",
			args:        args(nil),
			status:      http.StatusTooManyRequests,
			body:        `{"code":"busy","message":"archive search is busy"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeBusyOrUnavailable,
			wantText:    []string{"Retry in a few seconds", archiveNoAbsence},
		},
		{
			desc:        "budget_exhausted",
			args:        args(nil),
			status:      http.StatusTooManyRequests,
			body:        `{"code":"budget_exhausted","message":"log search unavailable"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeBusyOrUnavailable,
		},
		{
			desc:        "flag off 404 is not enabled",
			args:        args(nil),
			status:      http.StatusNotFound,
			body:        `{"error":"not found"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"archive search is not enabled for this organization"},
			notText:     []string{"status code"},
		},
		{
			desc:        "timeout",
			args:        args(nil),
			status:      http.StatusGatewayTimeout,
			body:        `{"code":"timeout","message":"archive search timed out"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeBusyOrUnavailable,
		},
		{
			desc:        "untyped 500",
			args:        args(nil),
			status:      http.StatusInternalServerError,
			body:        `oops`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeBusyOrUnavailable,
		},
		{
			desc:        "unknown 4xx code is other",
			args:        args(nil),
			status:      http.StatusConflict,
			body:        `{"code":"whatever","message":"x"}`,
			wantCalled:  true,
			wantIsError: true,
			wantOutcome: ArchiveOutcomeOther,
		},
		{
			desc:         "missing thread_id still calls without the header",
			args:         args(map[string]any{"thread_id": nil}),
			status:       http.StatusOK,
			body:         `{"items":[],"stats":{"complete":true,"absence_established":true,"matched":0,"matched_exact":true}}`,
			wantCalled:   true,
			wantNoThread: true,
			wantOutcome:  ArchiveOutcomeNoMatch,
		},
		{
			desc:        "missing tags make no call",
			args:        args(map[string]any{"tags": []any{" ", ","}}),
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"missing_source: tags is required"},
		},
		{
			desc:        "lookback only is forwarded without from and to",
			args:        args(map[string]any{"lookback": "15m", "from": nil, "to": nil}),
			status:      http.StatusOK,
			body:        absentBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "lookback": {"15m"}, "limit": {"20"}, "order": {"desc"}},
			wantOutcome: ArchiveOutcomeNoMatch,
			wantText:    []string{"Window last 15m in c1/prod", "No matching logs in last 15m."},
		},
		{
			desc:        "from and to only send no lookback",
			args:        args(map[string]any{"lookback": ""}),
			status:      http.StatusOK,
			body:        absentBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "from": {from}, "to": {to}, "limit": {"20"}, "order": {"desc"}},
			wantOutcome: ArchiveOutcomeNoMatch,
			wantText:    []string{"Window " + from + " to " + to + " in c1/prod"},
		},
		{
			desc:        "lookback and from/to are all forwarded",
			args:        args(map[string]any{"lookback": "1h"}),
			status:      http.StatusOK,
			body:        absentBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "lookback": {"1h"}, "from": {from}, "to": {to}, "limit": {"20"}, "order": {"desc"}},
			wantOutcome: ArchiveOutcomeNoMatch,
		},
		{
			desc:        "neither lookback nor from/to makes no call",
			args:        args(map[string]any{"from": nil, "to": nil}),
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"either provide from/to or just lookback"},
		},
		{
			desc:        "from without to makes no call",
			args:        args(map[string]any{"to": nil}),
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"either provide from/to or just lookback"},
		},
		{
			desc:        "window checks are left to the endpoint",
			args:        args(map[string]any{"lookback": "2h", "from": nil, "to": nil}),
			status:      http.StatusBadRequest,
			body:        `{"code":"invalid_argument","message":"window must be at most 1h0m0s; split it into several searches"}`,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "lookback": {"2h"}, "limit": {"20"}, "order": {"desc"}},
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"window must be at most 1h0m0s"},
		},
		{
			desc:        "limit over max",
			args:        args(map[string]any{"limit": 1001.0}),
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"limit must be between 1 and 1000"},
		},
		{
			desc:        "limit at max is sent",
			args:        args(map[string]any{"limit": 1000.0}),
			status:      http.StatusOK,
			body:        absentBody,
			wantCalled:  true,
			wantQuery:   url.Values{"datatype": {"logs"}, "tags": {"prod"}, "from": {from}, "to": {to}, "limit": {"1000"}, "order": {"desc"}},
			wantOutcome: ArchiveOutcomeNoMatch,
		},
		{
			desc:        "long body and attributes are not clipped",
			args:        args(nil),
			status:      http.StatusOK,
			body:        longBody,
			wantCalled:  true,
			wantOutcome: ArchiveOutcomeOK,
			wantText:    []string{longText, `attributes={"k":"` + longAttr + `"}`},
			notText:     []string{"truncated", "…"},
		},
		{
			desc:        "bad order",
			args:        args(map[string]any{"order": "newest"}),
			wantIsError: true,
			wantOutcome: ArchiveOutcomeRejected,
			wantText:    []string{"order must be asc or desc"},
		},
	}

	for _, tc := range tests {
		var called bool
		var gotPath, gotThread, gotToken string
		var hasThread bool
		var gotQuery url.Values
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			called = true
			gotPath, gotQuery = r.URL.Path, r.URL.Query()
			gotThread, gotToken = r.Header.Get("X-Thread-ID"), r.Header.Get("X-ED-API-Token")
			_, hasThread = r.Header["X-Thread-Id"]
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(tc.body))
		}))

		_, handler := GetArchiveLogSearchTool(newTestClient(srv.URL))
		res, err := handler(testCtx(), callToolRequest(tc.args))
		srv.Close()
		if err != nil {
			t.Errorf("%s: got err: %v, want: nil", tc.desc, err)
			continue
		}
		if called != tc.wantCalled {
			t.Errorf("%s: called: got: %v, want: %v", tc.desc, called, tc.wantCalled)
		}
		if called {
			if gotPath != "/v1/orgs/org123/archive_search/search" {
				t.Errorf("%s: path: got: %s, want: /v1/orgs/org123/archive_search/search", tc.desc, gotPath)
			}
			if gotToken != "tok" {
				t.Errorf("%s: token: got: %q, want: %q", tc.desc, gotToken, "tok")
			}
		}
		if tc.wantQuery != nil {
			if diff := cmp.Diff(tc.wantQuery, gotQuery); diff != "" {
				t.Errorf("%s: query mismatch: (-want, +got): %v", tc.desc, diff)
			}
		}
		if tc.wantThread != "" && gotThread != tc.wantThread {
			t.Errorf("%s: X-Thread-ID: got: %q, want: %q", tc.desc, gotThread, tc.wantThread)
		}
		if tc.wantNoThread && hasThread {
			t.Errorf("%s: X-Thread-ID: got: %q, want: absent", tc.desc, gotThread)
		}
		if res.IsError != tc.wantIsError {
			t.Errorf("%s: isError: got: %v, want: %v", tc.desc, res.IsError, tc.wantIsError)
		}
		sc, ok := res.StructuredContent.(map[string]any)
		if !ok {
			t.Errorf("%s: structuredContent: got: %T, want: map", tc.desc, res.StructuredContent)
			continue
		}
		if o, ok := sc["outcome"].(string); !ok || !outcomes[o] {
			t.Errorf("%s: outcome: got: %v, want: one of the outputSchema enum", tc.desc, sc["outcome"])
		}
		if sc["outcome"] != tc.wantOutcome {
			t.Errorf("%s: outcome: got: %v, want: %v", tc.desc, sc["outcome"], tc.wantOutcome)
		}
		if tc.wantSkipped != nil {
			if diff := cmp.Diff(tc.wantSkipped, toAnySlice(sc["skipped_tags"])); diff != "" {
				t.Errorf("%s: skipped_tags mismatch: (-want, +got): %v", tc.desc, diff)
			}
		}
		text := resultText(t, res)
		for _, w := range tc.wantText {
			if !strings.Contains(text, w) {
				t.Errorf("%s: text: got: %q, want it to contain: %q", tc.desc, text, w)
			}
		}
		for _, n := range tc.notText {
			if strings.Contains(text, n) {
				t.Errorf("%s: text: got: %q, want it without: %q", tc.desc, text, n)
			}
		}
	}
}

func TestArchiveStructuredKeepsEndpointJSON(t *testing.T) {
	tests := []struct {
		desc string
		body []byte
		want map[string]any
	}{
		{desc: "object", body: []byte(`{"items":[],"message":"m"}`), want: map[string]any{"outcome": "ok", "items": []any{}, "message": "m"}},
		{desc: "not json", body: []byte("bad gateway\n"), want: map[string]any{"outcome": "ok", "body": "bad gateway"}},
		{desc: "empty", body: nil, want: map[string]any{"outcome": "ok"}},
	}
	for _, tc := range tests {
		if diff := cmp.Diff(tc.want, archiveStructured("ok", tc.body)); diff != "" {
			t.Errorf("%s: structured mismatch: (-want, +got): %v", tc.desc, diff)
		}
	}
}

func TestArchiveToolSchema(t *testing.T) {
	tool, _ := GetArchiveLogSearchTool(newTestClient("http://unused"))
	if _, ok := tool.InputSchema.Properties["thread_id"]; ok {
		t.Errorf("thread_id: got: in the input schema, want: absent")
	}
	if diff := cmp.Diff([]string{"tags"}, tool.InputSchema.Required); diff != "" {
		t.Errorf("required mismatch: (-want, +got): %v", diff)
	}
	if !*tool.Annotations.ReadOnlyHint {
		t.Errorf("readOnlyHint: got: false, want: true")
	}
}

func toAnySlice(v any) []any {
	switch s := v.(type) {
	case []string:
		out := make([]any, len(s))
		for i, e := range s {
			out[i] = e
		}
		return out
	case []any:
		return s
	}
	return nil
}
