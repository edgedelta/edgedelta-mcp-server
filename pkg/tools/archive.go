package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/edgedelta/edgedelta-mcp-server/pkg/params"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// ArchiveLogSearchToolName is the name of the archived log search tool.
const ArchiveLogSearchToolName = "get_archive_log_search"

// Archive search outcomes, one per call, in structuredContent.outcome.
const (
	ArchiveOutcomeOK                = "ok"
	ArchiveOutcomeNoMatch           = "no_match"
	ArchiveOutcomeIncomplete        = "incomplete"
	ArchiveOutcomeUnknownSource     = "unknown_source"
	ArchiveOutcomeBusyOrUnavailable = "busy_or_unavailable"
	ArchiveOutcomeRejected          = "rejected"
	ArchiveOutcomeOther             = "other"
)

const (
	// archiveSearchTimeout sits above the admin's 55s deadline and under the caller's 60s, so the typed 504 arrives first.
	archiveSearchTimeout = 58 * time.Second

	archiveMaxTags      = 10
	archiveDefaultLimit = 20
	archiveMaxLimit     = 1000

	archiveNoAbsence   = "do not conclude absence of logs."
	archiveRecentLines = "For recent lines, use log patterns, or kubectl logs --since when available."
)

const archiveDescription = `Search archived logs using CQL (Common Query Language).

A fallback: use log patterns, events, metrics and traces first; call this only when they cannot answer (exact raw lines, a specific id or trace, inconclusive patterns), in a window you already know.

Fields (fixed; no discover_schema step):
- body: the log line, searched with bare words
- severity_text: values vary by source (ERROR, error), so prefer severity_text:("ERROR" OR "error") or a bare word
- trace_id, span_id
- Resource keys as key:value: service.name, host.name, k8s.namespace.name, ...
- Attributes as @key:value
- ed.tag: only values among the requested tags match
- ed.conf.id: only conf ids the requested tags resolve to
Field values are exact and case-sensitive; an unknown field matches nothing. Bare words are case-insensitive, quoted phrases are not.

CQL Syntax:
- Field equals: field:"value"
- Multiple values: field:("val1" OR "val2")
- Negation: -field:"value"
- Full-text search: just type words without field prefix (supported)

NOT SUPPORTED: Regular expressions (/pattern/ is searched as literal text), aggregations (count_unique, by {}, .rollup), id and ed.org.id clauses

Archive rules:
- tags (required): ed.tag values from the alert, event or resource; at most 10
- lookback, or from and to: window at most 1h, starting within the last 30 days
- limit: default 20, max 1000. order: desc (default) or asc

Only a result that says "No matching logs" establishes absence, and only for that exact query; an incomplete, busy or unavailable result never does. Confirm absence from a field-filtered query with bare words or a broader query.`

// archiveCodeOutcomes maps the endpoint's error codes; an unknown code is other.
var archiveCodeOutcomes = map[string]string{
	"unknown_source":       ArchiveOutcomeUnknownSource,
	"busy":                 ArchiveOutcomeBusyOrUnavailable,
	"budget_exhausted":     ArchiveOutcomeBusyOrUnavailable,
	"timeout":              ArchiveOutcomeBusyOrUnavailable,
	"missing_source":       ArchiveOutcomeRejected,
	"invalid_argument":     ArchiveOutcomeRejected,
	"invalid_query":        ArchiveOutcomeRejected,
	"unsupported_query":    ArchiveOutcomeRejected,
	"unsupported_datatype": ArchiveOutcomeRejected,
}

type archiveRequest struct {
	tags, skipped []string
	query         string
	lookback      string
	from, to      string
	limit         int
	order         string
	threadID      string
}

type archiveError struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	NextStep string `json:"next_step,omitempty"`
}

type archiveItem struct {
	Timestamp    string            `json:"timestamp"`
	SeverityText string            `json:"severity_text"`
	Body         string            `json:"body"`
	Resource     map[string]string `json:"resource"`
	Attributes   map[string]string `json:"attributes"`
	TraceID      string            `json:"trace_id"`
}

type archiveWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type archiveStats struct {
	Complete           bool            `json:"complete"`
	AbsenceEstablished bool            `json:"absence_established"`
	Matched            uint64          `json:"matched"`
	MatchedExact       bool            `json:"matched_exact"`
	Unsearched         []archiveWindow `json:"unsearched"`
	UnlandedTags       []string        `json:"unlanded_tags"`
}

type archiveSource struct {
	Conf string `json:"conf"`
	Tag  string `json:"tag"`
}

type archiveResponse struct {
	Items   []archiveItem   `json:"items"`
	Stats   archiveStats    `json:"stats"`
	Sources []archiveSource `json:"sources"`
}

// archiveOutputSchema leaves additional properties open because structuredContent passes the endpoint's JSON through.
const archiveOutputSchema = `{"type":"object","required":["outcome"],"properties":{
"outcome":{"type":"string","enum":["ok","no_match","incomplete","unknown_source","busy_or_unavailable","rejected","other"],"description":"Only no_match establishes absence, and only for that exact query."},
"items":{"type":"array","description":"Rows: timestamp, severity_text, body, resource, attributes, trace_id."},
"stats":{"type":"object","description":"complete, absence_established, matched, matched_exact, unsearched windows and unlanded_tags."},
"sources":{"type":"array","description":"The conf and tag pairs searched."},
"skipped_tags":{"type":"array","items":{"type":"string"},"description":"Tags over the per-search cap, not searched."},
"code":{"description":"The endpoint's error code."},
"next_step":{"description":"What to do after an error."},
"message":{"description":"The endpoint's message."},
"body":{"description":"An error body that was not a JSON object."}}}`

// GetArchiveLogSearchTool creates a tool to search archived raw logs.
func GetArchiveLogSearchTool(client Client) (mcp.Tool, server.ToolHandlerFunc) {
	tool := mcp.NewTool(ArchiveLogSearchToolName,
		mcp.WithRawOutputSchema(json.RawMessage(archiveOutputSchema)),
		mcp.WithTitleAnnotation("Search Archived Logs"),
		mcp.WithDescription(archiveDescription),
		mcp.WithArray("tags",
			mcp.Required(),
			mcp.Description("ed.tag values from the alert, event or resource; required, at most 10."),
			mcp.WithStringItems(),
			mcp.MinItems(1),
			mcp.MaxItems(archiveMaxTags),
		),
		mcp.WithString("query",
			mcp.Description(`CQL query string; empty matches every line. Examples:
- service.name:"api" AND severity_text:("ERROR" OR "error")
- k8s.namespace.name:"prod" AND -severity_text:"DEBUG" AND timeout
- @response.code > 400
- "connection refused" OR exception (full-text search)`),
			mcp.DefaultString(""),
		),
		mcp.WithString("lookback",
			mcp.Description("Lookback period in GOLANG duration format. e.g. (15m, 30m, 1h); at most 1h. Either provide from/to or just lookback."),
			mcp.DefaultString(""),
		),
		mcp.WithString("from",
			mcp.Description("Window start, RFC3339. Used when lookback is empty."),
			mcp.DefaultString(""),
		),
		mcp.WithString("to",
			mcp.Description("Window end, RFC3339; at most 1 hour after from. Used when lookback is empty."),
			mcp.DefaultString(""),
		),
		mcp.WithNumber("limit",
			mcp.Description("Limits the number of logs in the response. Default is 20, max is 1000."),
			mcp.Min(1),
			mcp.Max(archiveMaxLimit),
			mcp.DefaultNumber(archiveDefaultLimit),
		),
		mcp.WithString("order",
			mcp.Description("desc (newest first) or asc."),
			mcp.Enum("desc", "asc"),
			mcp.DefaultString("desc"),
		),
		mcp.WithReadOnlyHintAnnotation(true),
		mcp.WithIdempotentHintAnnotation(true),
		mcp.WithDestructiveHintAnnotation(false),
		mcp.WithOpenWorldHintAnnotation(false),
	)
	return tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		keys, err := FetchContextKeys(ctx)
		if err != nil {
			return nil, err
		}
		req, aerr := parseArchiveRequest(request)
		if aerr != nil {
			return archiveRejected(aerr), nil
		}

		ctx, cancel := context.WithTimeout(ctx, archiveSearchTimeout)
		defer cancel()

		searchURL, err := url.Parse(fmt.Sprintf("%s/v1/orgs/%s/archive_search/search", client.APIURL(), keys.OrgID))
		if err != nil {
			return nil, err
		}
		q := url.Values{"datatype": {"logs"}, "tags": req.tags, "limit": {fmt.Sprint(req.limit)}, "order": {req.order}}
		for k, v := range map[string]string{"query": req.query, "lookback": req.lookback, "from": req.from, "to": req.to} {
			if v != "" {
				q.Set(k, v)
			}
		}
		searchURL.RawQuery = q.Encode()
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %v", err)
		}
		httpReq.Header.Add("Content-Type", "application/json")
		if req.threadID != "" {
			httpReq.Header.Set("X-Thread-ID", req.threadID)
		}
		applyAuthHeader(httpReq, keys)

		resp, err := client.Do(httpReq)
		if err != nil {
			return archiveFailure(ArchiveOutcomeBusyOrUnavailable, nil, fmt.Sprintf("failed to search archived logs: %v; %s", err, archiveNoAbsence)), nil
		}
		body, err := io.ReadAll(resp.Body)
		if cerr := resp.Body.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return archiveFailure(ArchiveOutcomeBusyOrUnavailable, nil, fmt.Sprintf("failed to read archived log search response: %v; %s", err, archiveNoAbsence)), nil
		}
		if resp.StatusCode != http.StatusOK {
			return archiveHTTPFailure(resp.StatusCode, body), nil
		}
		return archiveSuccess(req, body), nil
	}
}

// parseArchiveRequest normalizes the arguments; the endpoint validates the time window, as for get_log_search.
func parseArchiveRequest(r mcp.CallToolRequest) (archiveRequest, *archiveError) {
	args := r.GetArguments()
	tags := normalizeTags(args["tags"])
	if len(tags) == 0 {
		return archiveRequest{}, &archiveError{Code: "missing_source", Message: "tags is required", NextStep: "pass the ed.tag of the alert or resource"}
	}
	req := archiveRequest{tags: tags, limit: archiveDefaultLimit, order: "desc"}
	if len(tags) > archiveMaxTags {
		req.tags, req.skipped = tags[:archiveMaxTags], tags[archiveMaxTags:]
	}
	// thread_id is appended by the AI wrapper, not declared, so other clients never see it.
	if t, ok := args["thread_id"].(string); ok {
		req.threadID = strings.TrimSpace(t)
	}

	var err error
	if req.query, err = params.Optional[string](r, "query"); err != nil {
		return req, invalidArgument("query must be a string")
	}
	if req.lookback, err = params.Optional[string](r, "lookback"); err != nil {
		return req, invalidArgument("lookback must be a duration string")
	}
	if req.from, err = params.Optional[string](r, "from"); err != nil {
		return req, invalidArgument("from must be RFC3339")
	}
	if req.to, err = params.Optional[string](r, "to"); err != nil {
		return req, invalidArgument("to must be RFC3339")
	}
	req.lookback, req.from, req.to = strings.TrimSpace(req.lookback), strings.TrimSpace(req.from), strings.TrimSpace(req.to)
	if req.lookback == "" && (req.from == "" || req.to == "") {
		return req, invalidArgument("either provide from/to or just lookback")
	}

	if v, ok := args["limit"]; ok && v != nil {
		l, ok := v.(float64)
		if !ok {
			return req, invalidArgument("limit must be an integer")
		}
		req.limit = int(math.Floor(l))
	}
	if req.limit < 1 || req.limit > archiveMaxLimit {
		return req, invalidArgument(fmt.Sprintf("limit must be between 1 and %d", archiveMaxLimit))
	}

	o, err := params.Optional[string](r, "order")
	if err != nil {
		return req, invalidArgument("order must be asc or desc")
	}
	if o = strings.ToLower(strings.TrimSpace(o)); o != "" {
		if o != "asc" && o != "desc" {
			return req, invalidArgument("order must be asc or desc")
		}
		req.order = o
	}
	return req, nil
}

// window names the requested range, since the response does not echo it.
func (r archiveRequest) window() string {
	if r.lookback != "" {
		return "last " + r.lookback
	}
	return r.from + " to " + r.to
}

func invalidArgument(msg string) *archiveError {
	return &archiveError{Code: "invalid_argument", Message: msg, NextStep: "fix the parameter and retry"}
}

// normalizeTags splits comma-separated values, trims and dedupes, keeping first-seen order.
func normalizeTags(v any) []string {
	var raw []string
	switch t := v.(type) {
	case string:
		raw = []string{t}
	case []string:
		raw = t
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				raw = append(raw, s)
			}
		}
	}
	var tags []string
	seen := make(map[string]bool)
	for _, r := range raw {
		for _, s := range strings.Split(r, ",") {
			if s = strings.TrimSpace(s); s != "" && !seen[s] {
				seen[s] = true
				tags = append(tags, s)
			}
		}
	}
	return tags
}

func archiveRejected(e *archiveError) *mcp.CallToolResult {
	text := fmt.Sprintf("failed to search archived logs: %s: %s.", e.Code, e.Message)
	if e.NextStep != "" {
		text += " Next step: " + e.NextStep + "."
	}
	return archiveFailure(ArchiveOutcomeRejected, e, text+" Do not conclude absence of logs.")
}

// archiveHTTPFailure keeps get_log_search's error text, followed by what the caller should do next.
func archiveHTTPFailure(status int, body []byte) *mcp.CallToolResult {
	// The endpoint answers 404 only when the org's archive search flag is off.
	if status == http.StatusNotFound {
		return archiveFailure(ArchiveOutcomeRejected, body, "archive search is not enabled for this organization")
	}
	var e archiveError
	if err := json.Unmarshal(body, &e); err != nil {
		e = archiveError{}
	}
	outcome, ok := archiveCodeOutcomes[e.Code]
	switch {
	case !ok && status >= http.StatusInternalServerError:
		outcome = ArchiveOutcomeBusyOrUnavailable
	case !ok:
		outcome = ArchiveOutcomeOther
	}

	var hint string
	switch {
	case e.Code == "busy":
		hint = "Archived log search is busy right now. Retry in a few seconds (a busy call does not use the search budget), or continue with other evidence; " + archiveNoAbsence
	case e.NextStep != "":
		hint = "Next step: " + e.NextStep + ". Do not conclude absence of logs."
	default:
		hint = "Do not conclude absence of logs."
	}
	text := fmt.Sprintf("failed to search archived logs, status code %d: %s\n%s", status, strings.TrimSpace(string(body)), hint)
	return archiveFailure(outcome, body, text)
}

// archiveFailure is an isError result whose structuredContent carries the outcome and the endpoint's error body.
func archiveFailure(outcome string, body any, text string) *mcp.CallToolResult {
	r := mcp.NewToolResultError(text)
	r.StructuredContent = archiveStructured(outcome, body)
	return r
}

// archiveStructured merges outcome into the endpoint's JSON object; a body that isn't one is kept under body.
func archiveStructured(outcome string, body any) map[string]any {
	m := map[string]any{}
	switch b := body.(type) {
	case []byte:
		if err := json.Unmarshal(b, &m); err != nil || m == nil {
			m = map[string]any{}
			if s := strings.TrimSpace(string(b)); s != "" {
				m["body"] = s
			}
		}
	case *archiveError:
		m["code"], m["message"] = b.Code, b.Message
		if b.NextStep != "" {
			m["next_step"] = b.NextStep
		}
	}
	m["outcome"] = outcome
	return m
}

func archiveSuccess(req archiveRequest, body []byte) *mcp.CallToolResult {
	var resp archiveResponse
	var probe struct {
		Items json.RawMessage `json:"items"`
	}
	if json.Unmarshal(body, &probe) != nil || len(probe.Items) == 0 || probe.Items[0] != '[' || json.Unmarshal(body, &resp) != nil {
		return archiveFailure(ArchiveOutcomeOther, body, "failed to search archived logs: the response was unreadable; "+archiveNoAbsence)
	}

	outcome := ArchiveOutcomeOK
	switch {
	case !resp.Stats.Complete:
		outcome = ArchiveOutcomeIncomplete
	case len(resp.Items) == 0 && !resp.Stats.AbsenceEstablished:
		// Complete but nothing read or tags not landed: absence is not established.
		outcome = ArchiveOutcomeIncomplete
	case len(resp.Items) == 0:
		outcome = ArchiveOutcomeNoMatch
	}
	sc := archiveStructured(outcome, body)
	if len(req.skipped) > 0 {
		sc["skipped_tags"] = req.skipped
	}
	return mcp.NewToolResultStructured(sc, renderArchive(req, resp))
}

// renderArchive writes guidance then rows, and never claims absence unless the endpoint established it.
func renderArchive(req archiveRequest, resp archiveResponse) string {
	st, items := resp.Stats, resp.Items
	srcs := make([]string, 0, len(resp.Sources))
	for _, s := range resp.Sources {
		srcs = append(srcs, s.Conf+"/"+s.Tag)
	}
	src := strings.Join(srcs, ", ")
	if src == "" {
		src = "no sources"
	}
	lines := []string{fmt.Sprintf("Window %s in %s", req.window(), src)}
	if len(req.skipped) > 0 {
		lines = append(lines, fmt.Sprintf("Not searched: tags %s (at most %d per search); search them separately; absence not established for them.", strings.Join(req.skipped, ", "), archiveMaxTags))
	}

	unlanded := dedupe(st.UnlandedTags)
	switch {
	case !st.Complete:
		edge := "newest"
		if req.order == "asc" {
			edge = "oldest"
		}
		lines = append(lines, fmt.Sprintf("At least %d matches, showing %d (%s); window not fully searched; results may not be the %s.", st.Matched, len(items), req.order, edge))
		for _, w := range st.Unsearched {
			lines = append(lines, fmt.Sprintf("Not searched: %s to %s; absence not established. Search this window to continue.", w.From, w.To))
		}
	case len(items) > 0 || st.AbsenceEstablished:
		matched := fmt.Sprintf("At least %d matches (total count unavailable)", st.Matched)
		if st.MatchedExact {
			matched = fmt.Sprintf("Matched %d", st.Matched)
		}
		lines = append(lines, fmt.Sprintf("%s, showing %d (%s).", matched, len(items), req.order))
	}

	switch {
	case len(items) == 0 && st.AbsenceEstablished:
		scope := ""
		if strings.TrimSpace(req.query) != "" {
			scope = fmt.Sprintf(" for query %s. This holds only if the field names and values in the query exist in these logs", strconv.Quote(req.query))
		}
		lines = append(lines, fmt.Sprintf("No matching logs in %s%s.", req.window(), scope))
	case len(items) == 0 && len(unlanded) > 0:
		noun := "tag"
		if len(unlanded) > 1 {
			noun = "tags"
		}
		lines = append(lines, fmt.Sprintf("No rows returned; no archived files after %s yet for %s %s, so absence not established, %s", req.to, noun, strings.Join(unlanded, ", "), archiveNoAbsence))
	case len(items) == 0:
		lines = append(lines, "No rows returned; absence not established, "+archiveNoAbsence)
	}
	if len(unlanded) > 0 {
		lines = append(lines, archiveRecentLines)
	}
	for _, g := range groupArchiveItems(items) {
		lines = append(lines, g.render())
	}
	return strings.Join(lines, "\n")
}

type archiveGroup struct {
	item             archiveItem
	count            int
	earliest, latest string
}

// groupArchiveItems folds rows with the same severity, service and body, in first-seen order.
func groupArchiveItems(items []archiveItem) []*archiveGroup {
	var groups []*archiveGroup
	index := make(map[[3]string]*archiveGroup)
	for _, it := range items {
		k := [3]string{it.SeverityText, archiveService(it), it.Body}
		g, ok := index[k]
		if !ok {
			g = &archiveGroup{item: it, earliest: it.Timestamp, latest: it.Timestamp}
			index[k] = g
			groups = append(groups, g)
		}
		g.count++
		if timeBefore(it.Timestamp, g.earliest) {
			g.earliest = it.Timestamp
		}
		if timeBefore(g.latest, it.Timestamp) {
			g.latest = it.Timestamp
		}
	}
	return groups
}

func (g *archiveGroup) render() string {
	it := g.item
	sev := it.SeverityText
	if sev == "" {
		sev = "-"
	}
	line := fmt.Sprintf("%s %s %s %s", it.Timestamp, sev, archiveService(it), it.Body)
	if g.count > 1 {
		return line + fmt.Sprintf(" [x%d, %s..%s]", g.count, g.earliest, g.latest)
	}
	if a, err := json.Marshal(it.Attributes); err == nil && len(it.Attributes) > 0 {
		line += " attributes=" + string(a)
	}
	if it.TraceID != "" {
		line += " trace_id=" + it.TraceID
	}
	return line
}

func archiveService(it archiveItem) string {
	if s := it.Resource["service.name"]; s != "" {
		return s
	}
	return "-"
}

func timeBefore(a, b string) bool {
	ta, err := time.Parse(time.RFC3339Nano, a)
	if err != nil {
		return false
	}
	tb, err := time.Parse(time.RFC3339Nano, b)
	if err != nil {
		return false
	}
	return ta.Before(tb)
}

func dedupe(s []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}
