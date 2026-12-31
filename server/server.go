package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/edgedelta/edgedelta-mcp-server/pkg/events"
	"github.com/edgedelta/edgedelta-mcp-server/pkg/skills"
	"github.com/edgedelta/edgedelta-mcp-server/pkg/tools"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

var (
	defaultServerConfig = serverConfig{
		apiURL:        "https://api.edgedelta.com",
		serverName:    "edgedelta-mcp-server",
		serverVersion: "0.0.1",
		serverTitle:   "Edge Delta",
		websiteURL:    "https://edgedelta.com",
		icons: []mcp.Icon{
			{Src: "https://app.edgedelta.com/icon-192.png", MIMEType: "image/png", Sizes: []string{"192x192"}},
			{Src: "https://app.edgedelta.com/icon.svg", MIMEType: "image/svg+xml", Sizes: []string{"any"}},
		},
		apiTokenHeader: "X-ED-API-Token",
		logger:         slog.Default(),
		skills:         skills.Embedded,
		// HTTP server options
		port:             8080,
		stateless:        true,
		disableStreaming: true,
	}
)

type Server interface {
	Start(ctx context.Context) error
}

type ServerType string

const (
	StdinServerType ServerType = "stdin"
	HTTPServerType  ServerType = "http"
)

func CreateServer(serverType ServerType, orgID, apiToken string, opts ...ServerOption) (Server, error) {
	switch serverType {
	case StdinServerType:
		return NewStdioServer(orgID, apiToken, opts...)
	case HTTPServerType:
		return NewHTTPServer(opts...)
	default:
		return nil, fmt.Errorf("invalid server type: %s", serverType)
	}
}

// newMCPServer builds the MCP server with its tools and resources, and the handlers of the extensions it offers.
func newMCPServer(c serverConfig, client tools.Client) (*server.MCPServer, extensions) {
	x := extensions{events: c.eventsHandler(client), skills: c.skillsHandler()}
	s := server.NewMCPServer(c.serverName, c.serverVersion,
		server.WithTitle(c.serverTitle),
		server.WithWebsiteURL(c.websiteURL),
		server.WithIcons(c.icons...),
		server.WithHooks(extensionHooks(x.skills != nil)),
	)
	AddCustomTools(s, client)
	AddCustomResources(s, client)
	if x.skills != nil {
		addSkillResources(s, x.skills)
	}
	return s, x
}

// skillsHandler serves the configured skills, or none when there are none or they can't be read.
func (c serverConfig) skillsHandler() *skills.Handler {
	if c.skills == nil {
		return nil
	}
	catalog, err := c.skills()
	if err != nil {
		c.logger.Error("Serving no skills", "error", err)
		return nil
	}
	if catalog == nil || len(catalog.Skills()) == 0 {
		return nil
	}
	return skills.NewHandler(catalog)
}

func AddCustomTools(s *server.MCPServer, client tools.Client) {
	// Discovery and query building tools
	s.AddTool(tools.GetDiscoverSchemaTool(client))
	s.AddTool(tools.GetSearchMetricsTool(client))
	s.AddTool(tools.GetValidateCQLTool())
	s.AddTool(tools.GetBuildCQLTool(client))

	// Pipeline management tools
	s.AddTool(tools.GetPipelinesTool(client))
	s.AddTool(tools.GetPipelineConfigTool(client))
	s.AddTool(tools.GetPipelineHistoryTool(client))
	s.AddTool(tools.DeployPipelineTool(client))
	s.AddTool(tools.AddPipelineSourceTool(client))
	s.AddTool(tools.ValidatePipelineConfigTool(client))
	s.AddTool(tools.SavePipelineConfigTool(client))
	s.AddTool(tools.RevertPipelineTool(client))

	// Pipeline live-capture tools
	s.AddTool(tools.StartPipelineCaptureTool(client))
	s.AddTool(tools.GetPipelineCaptureStatusTool(client))
	s.AddTool(tools.GetPipelineCaptureResultsTool(client))
	s.AddTool(tools.GetPipelineCaptureTaskTool(client))

	// Pipeline processor dry-run (test) tools
	s.AddTool(tools.TestPipelineOTTLTool(client))
	s.AddTool(tools.TestPipelineNodeTool(client))

	// Ingestion tools
	s.AddTool(tools.GetIngestionEndpointTool(client))

	// Facet tools
	s.AddTool(tools.FacetsTool, tools.FacetsToolHandler(client))
	s.AddTool(tools.FacetOptionsTool, tools.FacetOptionsToolHandler(client))

	// Search tools
	s.AddTool(tools.GetLogSearchTool(client))
	s.AddTool(tools.GetArchiveLogSearchTool(client))
	s.AddTool(tools.GetTraceTimelineTool(client))
	s.AddTool(tools.GetMetricSearchTool(client))
	s.AddTool(tools.GetEventSearchTool(client))
	s.AddTool(tools.GetLogPatternsTool(client))

	// Dashboard tools
	s.AddTool(tools.GetAllDashboardsTool(client))
	s.AddTool(tools.GetDashboardTool(client))

	// Graph/visualization tools
	s.AddTool(tools.GetLogGraphTool(client))
	s.AddTool(tools.GetMetricGraphTool(client))
	s.AddTool(tools.GetTraceGraphTool(client))
	s.AddTool(tools.GetPatternGraphTool(client))
}

func AddCustomResources(s *server.MCPServer, client tools.Client) {
	// Facet resources
	s.AddResourceTemplate(tools.FacetsResource, tools.FacetsResourceHandler(client))
	s.AddResourceTemplate(tools.FacetOptionsResource, tools.FacetOptionsResourceHandler(client))

	// Data resources
	s.AddResource(tools.ServicesResource, tools.ServicesResourceHandler(client))
	s.AddResource(tools.LogFacetKeysResource, tools.LogFacetKeysResourceHandler(client))
	s.AddResource(tools.MetricFacetKeysResource, tools.MetricFacetKeysResourceHandler(client))
	s.AddResource(tools.TraceFacetKeysResource, tools.TraceFacetKeysResourceHandler(client))
	s.AddResource(tools.PatternFacetKeysResource, tools.PatternFacetKeysResourceHandler(client))
	s.AddResource(tools.EventFacetKeysResource, tools.EventFacetKeysResourceHandler(client))
}

// serverConfig holds internal configuration
type serverConfig struct {
	apiURL         string
	appURL         string
	eventStore     events.Store
	eventSender    *events.Sender
	serverName     string
	serverVersion  string
	serverTitle    string
	websiteURL     string
	icons          []mcp.Icon
	apiTokenHeader string
	logger         *slog.Logger
	skills         func() (*skills.Catalog, error)

	// HTTP server options
	port             int
	stateless        bool
	disableStreaming bool
}

// ServerOption configures the MCP server
type ServerOption func(*serverConfig)

// WithAPIURL sets the API URL
func WithAPIURL(url string) ServerOption {
	return func(c *serverConfig) {
		c.apiURL = url
	}
}

// WithAppURL sets the Edge Delta app's origin, which events link to. It follows the API URL by default.
func WithAppURL(url string) ServerOption {
	return func(c *serverConfig) {
		c.appURL = url
	}
}

// WithEventSubscriptions offers webhook delivery of events, keeping subscriptions in store. The host delivers
// them, with events.Handler.Deliver, and puts each caller's principal in the request context with
// events.WithPrincipal.
func WithEventSubscriptions(store events.Store, sender *events.Sender) ServerOption {
	return func(c *serverConfig) {
		c.eventStore = store
		c.eventSender = sender
	}
}

func (c serverConfig) eventsHandler(client tools.Client) *events.Handler {
	var opts []events.Option
	if c.appURL != "" {
		opts = append(opts, events.WithAppURL(c.appURL))
	}
	if c.eventStore != nil {
		opts = append(opts, events.WithStore(c.eventStore, c.eventSender))
	}
	return events.NewHandler(client, opts...)
}

// WithSkills sets the skills the server offers through the MCP Skills extension, in place of the embedded ed-*
// skills. A nil catalog offers none, and leaves the extension undeclared.
func WithSkills(catalog *skills.Catalog) ServerOption {
	return func(c *serverConfig) {
		c.skills = func() (*skills.Catalog, error) { return catalog, nil }
	}
}

// WithServerName sets the server name
func WithServerName(name string) ServerOption {
	return func(c *serverConfig) {
		c.serverName = name
	}
}

// WithServerVersion sets the server version
func WithServerVersion(version string) ServerOption {
	return func(c *serverConfig) {
		c.serverVersion = version
	}
}

// WithAPITokenHeader sets the API token header name
func WithAPITokenHeader(header string) ServerOption {
	return func(c *serverConfig) {
		c.apiTokenHeader = header
	}
}

func WithLogger(logger *slog.Logger) ServerOption {
	return func(c *serverConfig) {
		c.logger = logger
	}
}
