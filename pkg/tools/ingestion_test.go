package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestGetIngestionEndpointLeavesTokensOut uses the backend's real test command format.
// fakeAPI has no /ingestion_token, so a token lookup, which can create a token, fails the test.
func TestGetIngestionEndpointLeavesTokensOut(t *testing.T) {
	srv := fakeAPI(t, map[string]apiResponse{
		"/confs": {200, `[
			{"id":"c1","tag":"AI-Connector-Telemetry-Pipeline","fleet_type":"IngestionPipeline"},
			{"id":"c2","tag":"rum","fleet_type":"IngestionPipeline"},
			{"id":"c3","tag":"prod","fleet_type":"Edge"}]`},
		"/confs/c1": {200, `{"id":"c1","content":"nodes:\n- name: github\n  type: http_ingestion_input\n- name: pagerduty\n  type: http_ingestion_input\n"}`},
		"/confs/c2": {200, `{"id":"c2","content":"nodes:\n- name: web\n  type: http_ingestion_input\n- name: out\n  type: ed_output\n"}`},
		"/ingestion_endpoints": {200, `{"https":{
			"base_url":"https://in.example.com",
			"path_for_data_type":{"log":"/logs"},
			"sample_data":{"log":"hello"},
			"test_commands":{"log":"curl -v -X POST \"https://in.example.com/logs\" -H \"Authorization: Bearer {TOKEN}\" -d 'hello'"}}}`},
	})
	_, handler := GetIngestionEndpointTool(newTestClient(srv.URL))

	res, err := handler(testCtx(), callToolRequest(nil))
	if err != nil {
		t.Fatalf("handler: %v", err)
	}
	if res.IsError {
		t.Fatalf("error result: %s", resultText(t, res))
	}
	var out getIngestionEndpointOut
	if err := json.Unmarshal([]byte(resultText(t, res)), &out); err != nil {
		t.Fatalf("result: %v", err)
	}

	var nodes []string
	for _, p := range out.Pipelines {
		nodes = append(nodes, p.ConfID+"/"+p.NodeName)
		if p.Error != "" {
			t.Errorf("%s: error = %q, want none", p.NodeName, p.Error)
		}
		if want := p.ConfID == "c1"; p.Default != want {
			t.Errorf("%s: default = %v, want %v", p.NodeName, p.Default, want)
		}
		wantCmd := `export ED_INGESTION_TOKEN="$(edx ingest token --conf-id '` + p.ConfID + `' --node-name '` + p.NodeName + `' | jq -r .raw_token)"`
		if p.TokenCommand != wantCmd {
			t.Errorf("%s: token_command = %s, want %s", p.NodeName, p.TokenCommand, wantCmd)
		}
		if len(p.Endpoints) != 1 {
			t.Errorf("%s: %d endpoints, want 1", p.NodeName, len(p.Endpoints))
			continue
		}
		want := ingestionEndpointOut{
			Protocol:    "http",
			DataType:    "log",
			URL:         "https://in.example.com/logs",
			SampleData:  "hello",
			TestCommand: `curl -i -X POST "https://in.example.com/logs" -H "Authorization: Bearer $ED_INGESTION_TOKEN" -d 'hello'`,
		}
		if got := p.Endpoints[0]; got != want {
			t.Errorf("%s: endpoint = %+v, want %+v", p.NodeName, got, want)
		}
	}
	if got, want := strings.Join(nodes, " "), "c1/github c1/pagerduty c2/web"; got != want {
		t.Errorf("nodes = %s, want %s", got, want)
	}
}

// TestTokenCommandQuotesNames checks that a node name from a pipeline config can't run as shell code.
func TestTokenCommandQuotesNames(t *testing.T) {
	got := tokenCommand("c1", `a'; $(touch x) "b`)
	want := `export ED_INGESTION_TOKEN="$(edx ingest token --conf-id 'c1' --node-name 'a'\''; $(touch x) "b' | jq -r .raw_token)"`
	if got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
