package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"gopkg.in/yaml.v3"
)

const (
	ingestionPipelineTag   = "AI-Connector-Telemetry-Pipeline"
	httpIngestionInputType = "http_ingestion_input"

	// ingestionTokenVar stands in for the token in test commands, so the shell fills it in and the chat never sees it.
	ingestionTokenVar = "$ED_INGESTION_TOKEN"
)

// testCommandReplacer fills in the token variable, and swaps curl's -v for -i, since -v prints the token.
var testCommandReplacer = strings.NewReplacer("{TOKEN}", ingestionTokenVar, "curl -v ", "curl -i ")

type ingestionEndpointOut struct {
	Protocol    string `json:"protocol"`
	DataType    string `json:"data_type" jsonschema:"Such as logs, metrics or traces."`
	URL         string `json:"url" jsonschema:"Needs the input's ingestion token in an Authorization: Bearer header."`
	SampleData  string `json:"sample_data,omitempty"`
	TestCommand string `json:"test_command,omitempty" jsonschema:"Sends sample_data to url, with the token from the ED_INGESTION_TOKEN environment variable."`
}

type ingestionPipelineOut struct {
	ConfID       string                 `json:"conf_id"`
	Name         string                 `json:"name"`
	NodeName     string                 `json:"node_name" jsonschema:"The HTTP ingestion input node the endpoints send to."`
	Default      bool                   `json:"default" jsonschema:"The org's auto-provisioned pipeline, to prefer when nothing else decides."`
	TokenCommand string                 `json:"token_command,omitempty" jsonschema:"Loads the input's ingestion token into ED_INGESTION_TOKEN with the edx CLI, without printing it."`
	Endpoints    []ingestionEndpointOut `json:"endpoints" jsonschema:"One per data type."`
	Error        string                 `json:"error,omitempty" jsonschema:"Why endpoints couldn't be resolved."`
}

type getIngestionEndpointOut struct {
	Pipelines []ingestionPipelineOut `json:"pipelines"`
}

// GetIngestionEndpointTool returns the ingestion URLs of every ingestion pipeline the caller can see, without tokens.
// It never looks a token up: results stay in chat history, and the backend creates a token that doesn't exist yet.
func GetIngestionEndpointTool(client Client) (tool mcp.Tool, handler server.ToolHandlerFunc) {
	return mcp.NewTool("get_ingestion_endpoint",
			outputSchema[getIngestionEndpointOut](),
			mcp.WithTitleAnnotation("Get Ingestion Endpoint"),
			mcp.WithDescription(`Returns Edge Delta ingestion endpoints for every ingestion pipeline in the org (logs, metrics, traces, events). Results never include ingestion tokens. Each HTTP ingestion input (node_name) has its own token, which decides where the data goes, and test_command reads it from the ED_INGESTION_TOKEN environment variable. To send data, run the input's token_command and then the endpoint's test_command in the same shell call; token_command needs jq and the edx CLI, logged in to this org. Without them, the user copies the token from the pipeline's page in the Edge Delta app and sets the variable. Never print a token or ask the user to paste one into the chat. Each pipeline includes default=true if it is the auto-provisioned default ("AI-Connector-Telemetry-Pipeline"); prefer the default unless the user has named a specific pipeline. Each endpoint carries a "protocol" field ("http" today; "grpc" may be added later). POST raw payload bodies to HTTP URLs, with an "Authorization: Bearer <token>" header, to send telemetry to Edge Delta.`),
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithIdempotentHintAnnotation(true),
			mcp.WithDestructiveHintAnnotation(false),
			mcp.WithOpenWorldHintAnnotation(false),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			confs, err := ListConfs(ctx, client)
			if err != nil {
				return nil, fmt.Errorf("failed to list configurations: %w", err)
			}

			ingestionConfs := filterIngestionConfs(confs)
			if len(ingestionConfs) == 0 {
				return mcp.NewToolResultError(fmt.Sprintf(
					"no ingestion pipelines (fleet_type=%q) visible to this caller. /confs returned %d entries: %s",
					IngestionPipelineFleetType, len(confs), summarizeConfs(confs),
				)), nil
			}

			endpoints, err := GetIngestionEndpoints(ctx, client)
			if err != nil {
				return nil, fmt.Errorf("failed to get ingestion endpoints: %w", err)
			}
			if endpoints.HTTPS == nil {
				return mcp.NewToolResultError("backend did not return HTTPS ingestion endpoints"), nil
			}
			base, err := url.Parse(endpoints.HTTPS.BaseURL)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("invalid base_url %q: %v", endpoints.HTTPS.BaseURL, err)), nil
			}

			var out getIngestionEndpointOut
			endpointsOut := buildEndpoints(base, endpoints.HTTPS)
			for _, c := range ingestionConfs {
				out.Pipelines = append(out.Pipelines, resolvePipeline(ctx, client, c, endpointsOut)...)
			}

			b, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal response: %w", err)
			}
			return structuredResult(b), nil
		}
}

// resolvePipeline expands a single ingestion-pipeline conf into one entry per
// HTTP ingest node it declares. If the conf detail can't be fetched or the
// YAML doesn't expose any HTTP ingest node, a single placeholder entry with
// an Error field is returned so the LLM has visibility into the failure.
func resolvePipeline(
	ctx context.Context,
	client Client,
	c *ConfSummary,
	endpoints []ingestionEndpointOut,
) []ingestionPipelineOut {
	isDefault := c.Tag == ingestionPipelineTag

	detail, err := GetConf(ctx, client, c.ID)
	if err != nil {
		return []ingestionPipelineOut{{
			ConfID:  c.ID,
			Name:    c.Tag,
			Default: isDefault,
			Error:   fmt.Sprintf("failed to fetch pipeline content: %v", err),
		}}
	}

	nodeNames := findHTTPIngestNodeNames(detail.Content)
	if len(nodeNames) == 0 {
		return []ingestionPipelineOut{{
			ConfID:  c.ID,
			Name:    c.Tag,
			Default: isDefault,
			Error:   fmt.Sprintf("no %q nodes in this pipeline", httpIngestionInputType),
		}}
	}

	out := make([]ingestionPipelineOut, 0, len(nodeNames))
	for _, nodeName := range nodeNames {
		out = append(out, ingestionPipelineOut{
			ConfID:       c.ID,
			Name:         c.Tag,
			NodeName:     nodeName,
			Default:      isDefault,
			TokenCommand: tokenCommand(c.ID, nodeName),
			Endpoints:    endpoints,
		})
	}
	return out
}

// tokenCommand returns a shell command that loads the input's token into ED_INGESTION_TOKEN without printing it.
func tokenCommand(confID, nodeName string) string {
	return fmt.Sprintf(`export ED_INGESTION_TOKEN="$(edx ingest token --conf-id %s --node-name %s | jq -r .raw_token)"`,
		shellQuote(confID), shellQuote(nodeName))
}

// shellQuote quotes s for a POSIX shell, so names from a pipeline config can't run as code.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildEndpoints(base *url.URL, cfg *HTTPSIngestionEndpoints) []ingestionEndpointOut {
	endpoints := make([]ingestionEndpointOut, 0, len(cfg.PathForDataType))
	for dataType, path := range cfg.PathForDataType {
		u := *base
		u.Path = strings.TrimRight(base.Path, "/") + "/" + strings.TrimLeft(path, "/")

		item := ingestionEndpointOut{Protocol: "http", DataType: dataType, URL: u.String()}
		if cfg.SampleData != nil {
			item.SampleData = cfg.SampleData[dataType]
		}
		if cmd, ok := cfg.TestCommands[dataType]; ok {
			item.TestCommand = testCommandReplacer.Replace(cmd)
		}
		endpoints = append(endpoints, item)
	}
	return endpoints
}

func filterIngestionConfs(confs []*ConfSummary) []*ConfSummary {
	out := make([]*ConfSummary, 0, len(confs))
	for _, c := range confs {
		if c == nil || c.FleetType != IngestionPipelineFleetType {
			continue
		}
		out = append(out, c)
	}
	return out
}

// pipelineYAML matches just the bits of a pipeline config we care about.
type pipelineYAML struct {
	Nodes []struct {
		Name string `yaml:"name"`
		Type string `yaml:"type"`
	} `yaml:"nodes"`
}

func findHTTPIngestNodeNames(content string) []string {
	if content == "" {
		return nil
	}
	var cfg pipelineYAML
	if err := yaml.Unmarshal([]byte(content), &cfg); err != nil {
		return nil
	}
	var names []string
	for _, n := range cfg.Nodes {
		if n.Type == httpIngestionInputType && n.Name != "" {
			names = append(names, n.Name)
		}
	}
	return names
}

// summarizeConfs returns a short debug string of fleet_type/tag pairs for each conf.
func summarizeConfs(confs []*ConfSummary) string {
	if len(confs) == 0 {
		return "[]"
	}
	parts := make([]string, 0, len(confs))
	for _, c := range confs {
		if c == nil {
			continue
		}
		parts = append(parts, fmt.Sprintf("{id=%s fleet_type=%q tag=%q}", c.ID, c.FleetType, c.Tag))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
