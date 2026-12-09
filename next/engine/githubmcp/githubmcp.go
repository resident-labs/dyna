// Package githubmcp serves GitHub's own MCP server, github-mcp-server, to boxes: every read-only tool it has, with the engine's
// token, which never leaves this process.
package githubmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"

	"github.com/github/github-mcp-server/v2/pkg/github"
	"github.com/github/github-mcp-server/v2/pkg/http/transport"
	"github.com/github/github-mcp-server/v2/pkg/inventory"
	"github.com/github/github-mcp-server/v2/pkg/observability"
	"github.com/github/github-mcp-server/v2/pkg/observability/metrics"
	"github.com/github/github-mcp-server/v2/pkg/raw"
	"github.com/github/github-mcp-server/v2/pkg/translations"
	"github.com/github/github-mcp-server/v2/pkg/utils"
	gogithub "github.com/google/go-github/v92/github"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/githubwrites"
	"github.com/shurcooL/githubv4"
)

const module = "github.com/github/github-mcp-server/v2"

// features turns on upstream's read tools that wait behind a flag: file blame, issue dependencies and duplicate issues.
var features = []string{github.FeatureFlagFileBlame, github.FeatureFlagIssueDependencies, github.FeatureFlagDuplicateDetection}

// excluded is upstream's helper for MCP Apps forms. Pi shows no such forms, and the other tools read the same data.
var excluded = []string{"ui_get"}

// contentWindow is how many lines of a job log one read keeps, upstream's default.
const contentWindow = 5000

// Handler serves github-mcp-server over streamable HTTP, built as upstream's own stdio server builds it with every toolset. A
// room's boxes see every read tool and, besides, the write tools of the groups its githubWrites setting turns on, which the
// request's context carries (githubwrites.WithAllowed); with none on, the server is upstream's --read-only one. There is one
// server for each set of groups, made when a room first needs it, and each is stateless, so it answers every box of any room with
// that set. Each request to GitHub takes the token here and goes through the githubwrites guard, which lets a read through to reads
// (it spends the engine's GitHub quota) and a write only if the room's setting allows exactly that write.
func Handler(ctx context.Context, token string, reads http.RoundTripper, owns func(context.Context, contract.RepoName, int) (bool, error), canPush func(context.Context, contract.RepoName, string) (bool, error)) (http.Handler, error) {
	host, err := utils.NewAPIHost("")
	if err != nil {
		return nil, err
	}
	restURL, _ := host.BaseRESTURL(ctx)
	uploadURL, _ := host.UploadURL(ctx)
	graphQLURL, _ := host.GraphqlURL(ctx)
	rawURL, _ := host.RawURL(ctx)
	version := upstreamVersion()
	guard := &githubwrites.Guard{Base: reads, API: restURL, Owns: owns, CanPush: canPush}
	// The token goes only to GitHub's own hosts, so a redirect elsewhere does not carry it.
	allowed := []string{restURL.Host, uploadURL.Host, graphQLURL.Host, rawURL.Host}
	signed := func(next http.RoundTripper) *http.Client {
		agent := &transport.UserAgentTransport{Transport: next, Agent: "dyna github-mcp-server/" + version}
		return &http.Client{Transport: &transport.BearerAuthTransport{Transport: agent, Token: token, AllowedHosts: allowed}}
	}
	rest, err := gogithub.NewClient(gogithub.WithHTTPClient(signed(&transport.ETagTransport{Transport: guard})), gogithub.WithEnterpriseURLs(restURL.String(), uploadURL.String()))
	if err != nil {
		return nil, err
	}
	// Raw file bodies skip the ETag cache, as upstream's do, so large files are not kept in memory.
	rawREST, err := gogithub.NewClient(gogithub.WithHTTPClient(signed(reads)), gogithub.WithEnterpriseURLs(restURL.String(), uploadURL.String()))
	if err != nil {
		return nil, err
	}
	rawClient, err := raw.NewClient(rawREST, rawURL)
	if err != nil {
		return nil, err
	}
	graphQL := githubv4.NewEnterpriseClient(graphQLURL.String(), signed(&transport.GraphQLFeaturesTransport{Transport: guard}))

	logger := slog.New(slog.NewTextHandler(log.Writer(), &slog.HandlerOptions{Level: slog.LevelWarn}))
	exporters, err := observability.NewExporters(logger, metrics.NewNoopMetrics())
	if err != nil {
		return nil, err
	}
	enabled := func(_ context.Context, flag string) (bool, error) { return slices.Contains(features, flag), nil }
	t := translations.NullTranslationHelper
	deps := github.NewBaseDeps(rest, graphQL, rawClient, nil, t, github.FeatureFlags{}, contentWindow, enabled, exporters)

	var mu sync.Mutex
	servers := map[string]*mcp.Server{}
	// compact is agy's listing of the same tools (compact.go); there is one server for each set of groups and each listing.
	serverFor := func(grant contract.GitHubWrites, compact bool) (*mcp.Server, error) {
		mu.Lock()
		defer mu.Unlock()
		names := githubwrites.ToolNames(grant)
		key := strings.Join(names, " ")
		if compact {
			key += "|agy"
		}
		if servers[key] != nil {
			return servers[key], nil
		}
		offered := func(tool *inventory.ServerTool) bool {
			// A tool upstream makes in two variants for a feature flag is offered as the one the flags pick; the other must not take its help.
			flagged := tool.FeatureRule.Enabled(func(flag inventory.FeatureFlag) bool { return slices.Contains(features, string(flag)) })
			return flagged && !slices.Contains(excluded, tool.Tool.Name) && (tool.IsReadOnly() || slices.Contains(names, tool.Tool.Name))
		}
		help := map[string]string{}
		tools := github.AllTools(t, github.WithHost(utils.HostTypeDotcom))
		for i := range tools {
			tool := &tools[i].Tool
			if slices.Contains(names, tool.Name) {
				githubwrites.Describe(grant, tool)
			}
			switch schema, _ := tool.InputSchema.(*jsonschema.Schema); tool.Name {
			case "get_file_contents":
				tools[i].AddHandlerMiddleware(func(any) inventory.ToolHandlerMiddleware { return rewriteShortSHA })
				first, rest, ok := strings.Cut(tool.Description, "\n")
				tool.Description = strings.TrimRight(first, ".") + ". Pass commit SHAs in sha (ref is for branches and tags)."
				if ok && rest != "" {
					tool.Description += "\n" + rest
				}
			case "get_job_logs":
				_, rest, ok := strings.Cut(tool.Description, "\n")
				tool.Description = "Get logs for GitHub Actions workflow jobs: pass job_id for one job, or run_id with failed_only=true for failed jobs."
				if ok && rest != "" {
					tool.Description += "\n" + rest
				}
			case "actions_list":
				tools[i].AddHandlerMiddleware(func(any) inventory.ToolHandlerMiddleware { return flattenJobs })
				tool.Description += "\nlist_workflow_jobs returns {total_count, jobs: [...]}; jobs is the list itself."
			case "projects_write":
				// issue_number resolves only issues; agents passed a PR's number and got "Could not resolve to an Issue".
				tool.Description += "\nupdate_project_item's issue_number finds issues only. For a pull request, pass item_id or node_id: add_project_item returns them, and projects_list list_project_items shows them."
				// Some models (grok) send {} for a oneOf object. The advertised field lists its keys plainly; the handler still
				// requires id or name, not both, and a value.
				if schema == nil {
					break
				}
				if field := schema.Properties["updated_field"]; field != nil {
					flat := *field
					flat.OneOf = nil
					flat.Required = []string{"value"}
					flat.Properties = map[string]*jsonschema.Schema{
						"id":    {Type: "integer", Description: "The numeric project field ID. Give id or name, not both."},
						"name":  {Type: "string", Description: "The project field name, such as Status. Matching is case-insensitive."},
						"value": {Description: "The value to apply; null clears the field."},
					}
					properties := maps.Clone(schema.Properties)
					properties["updated_field"] = &flat
					copied := *schema
					copied.Properties = properties
					tool.InputSchema = &copied
				}
			}
			if compact && offered(&tools[i]) {
				text, err := compactTool(tool)
				if err != nil {
					return nil, fmt.Errorf("compact %s: %w", tool.Name, err)
				}
				help[tool.Name] = text
			}
		}
		inventory, err := inventory.NewBuilder().SetTools(tools).SetResources(github.AllResources(t)).SetPrompts(github.AllPrompts(t)).
			WithDeprecatedAliases(github.DeprecatedToolAliases).
			WithReadOnly(len(names) == 0).
			WithToolsets([]string{"all"}).
			WithExcludeTools(excluded).
			WithFilter(func(_ context.Context, tool *inventory.ServerTool) (bool, error) {
				return offered(tool), nil
			}).
			WithServerInstructions().
			WithFeatureChecker(enabled).
			Build()
		if err != nil {
			return nil, fmt.Errorf("github-mcp-server tools: %w", err)
		}
		server, err := github.NewMCPServer(ctx, &github.MCPServerConfig{Version: version, Translator: t, ReadOnly: len(names) == 0, ContentWindowSize: contentWindow, Logger: logger}, deps, inventory)
		if err != nil {
			return nil, fmt.Errorf("github-mcp-server: %w", err)
		}
		if compact {
			tool, handler := helpTool(help)
			server.AddTool(tool, handler)
			server.AddReceivingMiddleware(withHelp(help))
		}
		servers[key] = server
		return server, nil
	}
	// Building the read-only server now reports a broken build at start-up, not at a box's first call.
	if _, err := serverFor(contract.GitHubWrites{}, false); err != nil {
		return nil, err
	}
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		server, err := serverFor(githubwrites.AllowedFrom(r.Context()), strings.HasPrefix(r.URL.Path, contract.GitHubAgyPath))
		if err != nil {
			log.Printf("GitHub tools for a room: %v", err)
			return nil
		}
		return server
	}, &mcp.StreamableHTTPOptions{Stateless: true}), nil
}

// rewriteShortSHA wraps get_file_contents so a 7-39 char hex ref (with sha absent or empty) is passed in sha.
// Upstream only recognizes 40-char SHAs in ref.
func rewriteShortSHA(handle mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req != nil && req.Params != nil {
			var args map[string]json.RawMessage
			var sha, ref string
			if json.Unmarshal(req.Params.Arguments, &args) == nil && (args["sha"] == nil || json.Unmarshal(args["sha"], &sha) == nil && sha == "") && json.Unmarshal(args["ref"], &ref) == nil && len(ref) >= 7 && len(ref) <= 39 {
				hex := true
				for i := range len(ref) {
					c := ref[i]
					if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
						hex = false
						break
					}
				}
				if hex {
					args["sha"] = args["ref"]
					delete(args, "ref")
					if encoded, err := json.Marshal(args); err == nil {
						params := *req.Params
						params.Arguments = encoded
						copied := *req
						copied.Params = &params
						req = &copied
					}
				}
			}
		}
		return handle(ctx, req)
	}
}

// flattenJobs wraps actions_list so list_workflow_jobs answers {"total_count": n, "jobs": [...]}, as GitHub's API and the
// tool's other methods do. Upstream wraps that object in one more {"jobs": ...}, and agents reading .jobs as the array failed.
// It is middleware: upstream's typed tools register their own handler and ignore a replaced HandlerFunc.
func flattenJobs(handle mcp.ToolHandler) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		result, err := handle(ctx, req)
		if err != nil || result == nil || result.IsError || len(result.Content) != 1 {
			return result, err
		}
		text, ok := result.Content[0].(*mcp.TextContent)
		if !ok {
			return result, err
		}
		var outer map[string]json.RawMessage
		if json.Unmarshal([]byte(text.Text), &outer) != nil || len(outer) != 1 || outer["jobs"] == nil || !bytes.HasPrefix(bytes.TrimSpace(outer["jobs"]), []byte("{")) {
			return result, err
		}
		flat := *text
		flat.Text = string(outer["jobs"])
		copied := *result
		copied.Content = []mcp.Content{&flat}
		return &copied, nil
	}
}

// upstreamVersion is the github-mcp-server version this binary was built with.

func upstreamVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == module {
				return dep.Version
			}
		}
	}
	return "unknown"
}
