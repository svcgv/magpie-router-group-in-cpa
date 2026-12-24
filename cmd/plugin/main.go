package main

import "C"

import (
	_ "embed"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	wire "github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/native"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi/v2/pb"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

//go:embed ui.html
var ui []byte

const pluginID = "magpie-router-group"

// runtimeSnapshot is published atomically only after strict decoding and
// compilation succeed. Old requests keep their captured snapshot; a new
// generation gets fresh intent/continuity state.
type runtimeSnapshot struct {
	engine     *router.Engine
	cfg        router.Config
	revision   string
	generation uint64
	intent     *intentCache
	continuity *continuityRuntime
	usage      *usageStore
}

var (
	current           atomic.Pointer[runtimeSnapshot]
	generationCounter atomic.Uint64
	applyMu           sync.Mutex
)

func compileSnapshot(data []byte) (*runtimeSnapshot, error) {
	normalized, err := router.DecodeConfig(data)
	if err != nil {
		return nil, err
	}
	engine, err := router.Compile(normalized)
	if err != nil {
		return nil, err
	}
	snap := &runtimeSnapshot{
		engine:     engine,
		cfg:        engine.Config(),
		revision:   engine.ConfigRevision(),
		generation: generationCounter.Add(1),
		intent:     newIntentCache(time.Now, 15*time.Minute, 1024, 1024),
		continuity: newContinuityRuntime(time.Now),
		usage:      newUsageStore(time.Now),
	}
	return snap, nil
}

// applySnapshot strictly validates and compiles the new config, publishing it
// atomically only on success. Errors keep the previous snapshot intact.
func applySnapshot(data []byte) (*runtimeSnapshot, error) {
	applyMu.Lock()
	defer applyMu.Unlock()
	snap, err := compileSnapshot(data)
	if err != nil {
		return nil, err
	}
	current.Store(snap)
	return snap, nil
}

func main() {}

//export cliproxy_plugin_init_v2
func cliproxy_plugin_init_v2(host, plugin unsafe.Pointer) C.int {
	return C.int(native.Init(host, plugin, dispatch, nil))
}

type execRequest struct {
	pluginapi.ExecutorRequest
	StreamID       string `json:"stream_id"`
	HostCallbackID string `json:"host_callback_id"`
}

type hostRequest struct {
	pluginapi.HostModelExecutionRequest
	HostCallbackID string `json:"host_callback_id"`
}

type managementRequest struct {
	pluginapi.ManagementRequest
	HostCallbackID string `json:"host_callback_id"`
}

func registrationResult() *wire.Result {
	return &wire.Result{Data: map[string]any{
		"schema_version": pluginabi.SchemaVersion,
		"metadata": pluginapi.Metadata{
			Name: pluginID, Version: "0.1.2", Author: "svcgv",
			GitHubRepository: "https://github.com/svcgv/magpie-router-group-in-cpa",
		},
		"capabilities": map[string]any{
			"model_registrar": true, "model_router": true, "executor": true,
			"usage_plugin":            true,
			"executor_model_scope":    "static",
			"executor_input_formats":  []string{"openai", "openai-response", "claude", "gemini"},
			"executor_output_formats": []string{"openai", "openai-response", "claude", "gemini"},
			"management_api":          true,
		},
	}}
}

// managementResources is the plugin resource registration boundary consumed
// by dispatch. Management routes and handlers live in management.go.
func managementResources() []any {
	return []any{map[string]any{"Path": "/ui", "Menu": "路由组", "Description": "管理路由组"}}
}

func managementJSON(status int, body []byte) *wire.Result {
	return &wire.Result{Data: pluginapi.ManagementResponse{
		StatusCode: status,
		Headers: http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"Cache-Control": []string{"no-store"},
		},
		Body: body,
	}}
}

func dispatch(call *wire.Call) (*wire.Result, error) {
	switch call.Method() {
	case pluginabi.MethodPluginQuiesce:
		return nil, nil
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		var req struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		if _, err := applySnapshot(req.ConfigYAML); err != nil {
			return nil, err
		}
		return registrationResult(), nil
	case pluginabi.MethodManagementRegister:
		return &wire.Result{Data: map[string]any{"resources": managementResources(), "routes": managementRoutes()}}, nil
	case pluginabi.MethodManagementHandle:
		var req managementRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		return handleManagement(call, req)
	case pluginabi.MethodModelRegister:
		snap := current.Load()
		var ms []pluginapi.ModelInfo
		if snap != nil && snap.engine != nil {
			for _, g := range snap.engine.Groups() {
				ms = append(ms, pluginapi.ModelInfo{ID: "group/" + g.ID, Object: "model", OwnedBy: pluginID, DisplayName: g.Name, UserDefined: true})
			}
		}
		return &wire.Result{Data: pluginapi.ModelRegistrationResponse{Provider: pluginID, Models: ms}}, nil
	case pluginabi.MethodModelRoute:
		var req pluginapi.ModelRouteRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		snap := current.Load()
		if snap != nil && snap.engine != nil && snap.engine.Has(req.RequestedModel) {
			return &wire.Result{Data: pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetSelf, Reason: "routing group"}}, nil
		}
		return &wire.Result{Data: pluginapi.ModelRouteResponse{}}, nil
	case pluginabi.MethodExecutorIdentifier:
		return &wire.Result{Data: map[string]string{"identifier": pluginID}}, nil
	case pluginabi.MethodExecutorExecute:
		var req execRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		snap := current.Load()
		if snap == nil {
			return nil, pluginabi.NewError("not_configured", "router not configured", 503)
		}
		resp, err := executeNonStream(call.HostClient(), snap, req)
		if err != nil {
			return nil, err
		}
		return &wire.Result{Data: resp}, nil
	case pluginabi.MethodExecutorExecuteStream:
		var req execRequest
		if err := call.Decode(&req); err != nil {
			return nil, err
		}
		snap := current.Load()
		if snap == nil {
			return nil, pluginabi.NewError("not_configured", "router not configured", 503)
		}
		if err := startStream(call.HostClient(), snap, req); err != nil {
			return nil, err
		}
		return &wire.Result{Data: map[string]any{"headers": http.Header{"Content-Type": []string{"text/event-stream"}}}, Mode: pb.StreamMode_ASYNC}, nil
	case pluginabi.MethodExecutorCountTokens:
		return nil, pluginabi.NewError("unsupported", "token counting is not supported by routing groups")
	case pluginabi.MethodUsageHandle:
		var record pluginapi.UsageRecord
		if err := call.Decode(&record); err != nil {
			return nil, err
		}
		if snap := current.Load(); snap != nil && snap.usage != nil {
			snap.usage.Record(record)
		}
		return &wire.Result{Data: struct{}{}}, nil
	default:
		return nil, pluginabi.NewError("unknown_method", "unknown method: "+call.Method())
	}
}
