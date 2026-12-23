package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

type execCall struct {
	Method      string
	Model       string
	Provider    string
	AuthID      string
	CallerScope string
	Stream      bool
	Body        []byte
}

type emitCall struct {
	StreamID string
	Payload  []byte
}

type closeCall struct {
	StreamID string
	Error    string
	Detail   *pluginabi.Error
}

type streamScript struct {
	Status   int
	Err      error
	StreamID string
	Chunks   []pluginapi.HostModelStreamReadResponse
}

// fakeHost implements every host callback used by the runtime so tests can
// assert exact calls, accounts, stream ordering and error paths.
type fakeHost struct {
	mu sync.Mutex

	calls     []string
	execCalls []execCall

	answer    string
	answers   map[string]string
	status    int
	statuses  map[string]int
	errors    map[string]error
	executeFn func(hostRequest) (pluginapi.HostModelExecutionResponse, error)

	catalog    pluginapi.HostModelCatalogResponse
	catalogErr error

	authModels    pluginapi.HostAuthModelsResponse
	authModelsErr error
	authFiles     []pluginapi.HostAuthFileEntry
	authListErr   error

	contextDone   bool
	contextDoneFn func() bool

	streamScripts  []streamScript
	streamOpened   []execCall
	streamReads    map[string]int
	streamChunks   map[string][]pluginapi.HostModelStreamReadResponse
	streamReadFn   func(streamID string, n int) (pluginapi.HostModelStreamReadResponse, error)
	streamOpenErr  error
	upstreamCloses []string
	emits          []emitCall
	emitErrAt      int
	emitCount      int
	downCloses     []closeCall
	downCloseCh    chan closeCall
}

func (h *fakeHost) Do(method string, in, out any, _ bool) error {
	switch method {
	case pluginabi.MethodHostModelCatalog:
		h.mu.Lock()
		err := h.catalogErr
		cat := h.catalog
		h.mu.Unlock()
		if err != nil {
			return err
		}
		if out != nil {
			*out.(*pluginapi.HostModelCatalogResponse) = cat
		}
		return nil
	case pluginabi.MethodHostAuthModels:
		h.mu.Lock()
		err := h.authModelsErr
		models := h.authModels
		h.mu.Unlock()
		if err != nil {
			return err
		}
		if out != nil {
			cp := pluginapi.HostAuthModelsResponse{Credentials: append([]pluginapi.HostAuthModels(nil), models.Credentials...)}
			*out.(*pluginapi.HostAuthModelsResponse) = cp
		}
		return nil
	case pluginabi.MethodHostAuthList:
		h.mu.Lock()
		err := h.authListErr
		files := append([]pluginapi.HostAuthFileEntry(nil), h.authFiles...)
		h.mu.Unlock()
		if err != nil {
			return err
		}
		if out != nil {
			*out.(*hostAuthListResponse) = hostAuthListResponse{Files: files}
		}
		return nil
	case pluginabi.MethodHostContextDone:
		h.mu.Lock()
		fn := h.contextDoneFn
		done := h.contextDone
		h.mu.Unlock()
		if fn != nil {
			done = fn()
		}
		if out != nil {
			*out.(*pluginapi.HostContextDoneResponse) = pluginapi.HostContextDoneResponse{Done: done}
		}
		return nil
	case pluginabi.MethodHostModelExecute:
		req, ok := in.(hostRequest)
		if !ok {
			return fmt.Errorf("unexpected host model request type")
		}
		call := execCall{
			Method: method, Model: req.Model, Provider: req.ForcedProvider, AuthID: req.AuthID,
			CallerScope: req.CallerScope, Stream: req.Stream, Body: append([]byte(nil), req.Body...),
		}
		h.mu.Lock()
		h.calls = append(h.calls, req.Model)
		h.execCalls = append(h.execCalls, call)
		fn := h.executeFn
		status := h.status
		if s, ok := h.statuses[req.Model]; ok {
			status = s
		}
		modelErr := h.errors[req.Model]
		answer := h.answer
		if a, ok := h.answers[req.Model]; ok {
			answer = a
		}
		h.mu.Unlock()
		if fn != nil {
			resp, err := fn(req)
			if err != nil {
				return err
			}
			if out != nil {
				*out.(*pluginapi.HostModelExecutionResponse) = resp
			}
			return nil
		}
		if modelErr != nil {
			return modelErr
		}
		if status != 0 {
			resp := pluginapi.HostModelExecutionResponse{StatusCode: status, Body: []byte("upstream error body")}
			if out != nil {
				*out.(*pluginapi.HostModelExecutionResponse) = resp
			}
			return nil
		}
		body := []byte(fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, answer))
		if answer == "" {
			body = []byte(`{"choices":[{"message":{"content":"0"}}]}`)
		}
		if out != nil {
			*out.(*pluginapi.HostModelExecutionResponse) = pluginapi.HostModelExecutionResponse{StatusCode: 200, Body: body}
		}
		return nil
	case pluginabi.MethodHostModelExecuteStream:
		req, ok := in.(hostRequest)
		if !ok {
			return fmt.Errorf("unexpected stream request type")
		}
		call := execCall{
			Method: method, Model: req.Model, Provider: req.ForcedProvider, AuthID: req.AuthID,
			CallerScope: req.CallerScope, Stream: req.Stream, Body: append([]byte(nil), req.Body...),
		}
		h.mu.Lock()
		h.streamOpened = append(h.streamOpened, call)
		idx := len(h.streamOpened) - 1
		openErr := h.streamOpenErr
		var script streamScript
		if idx < len(h.streamScripts) {
			script = h.streamScripts[idx]
		}
		if script.Err != nil {
			openErr = script.Err
		}
		h.mu.Unlock()
		if openErr != nil {
			return openErr
		}
		resp := pluginapi.HostModelStreamResponse{StatusCode: script.Status}
		if resp.StatusCode == 0 {
			resp.StatusCode = 200
		}
		if script.Status < 400 {
			id := script.StreamID
			if id == "" {
				id = fmt.Sprintf("upstream-%d", idx+1)
			}
			resp.StreamID = id
			h.mu.Lock()
			if h.streamReads == nil {
				h.streamReads = map[string]int{}
			}
			if h.streamChunks == nil {
				h.streamChunks = map[string][]pluginapi.HostModelStreamReadResponse{}
			}
			h.streamChunks[id] = append([]pluginapi.HostModelStreamReadResponse(nil), script.Chunks...)
			h.mu.Unlock()
		}
		if out != nil {
			*out.(*pluginapi.HostModelStreamResponse) = resp
		}
		return nil
	case pluginabi.MethodHostModelStreamRead:
		req, ok := in.(pluginapi.HostModelStreamReadRequest)
		if !ok {
			return fmt.Errorf("unexpected stream read request type")
		}
		h.mu.Lock()
		fn := h.streamReadFn
		n := h.streamReads[req.StreamID]
		h.streamReads[req.StreamID] = n + 1
		chunks := h.streamChunks[req.StreamID]
		h.mu.Unlock()
		if fn != nil {
			chunk, err := fn(req.StreamID, n)
			if err == nil && out != nil {
				*out.(*pluginapi.HostModelStreamReadResponse) = chunk
			}
			return err
		}
		chunk := pluginapi.HostModelStreamReadResponse{Done: true}
		if n < len(chunks) {
			chunk = chunks[n]
		}
		if out != nil {
			*out.(*pluginapi.HostModelStreamReadResponse) = chunk
		}
		return nil
	case pluginabi.MethodHostModelStreamClose:
		req, ok := in.(pluginapi.HostModelStreamCloseRequest)
		if !ok {
			return fmt.Errorf("unexpected stream close request type")
		}
		h.mu.Lock()
		h.upstreamCloses = append(h.upstreamCloses, req.StreamID)
		h.mu.Unlock()
		return nil
	case pluginabi.MethodHostStreamEmit:
		req, ok := in.(streamEmitRequest)
		if !ok {
			return fmt.Errorf("unexpected stream emit request type")
		}
		h.mu.Lock()
		h.emitCount++
		fail := h.emitErrAt > 0 && h.emitCount == h.emitErrAt
		if !fail {
			h.emits = append(h.emits, emitCall{StreamID: req.StreamID, Payload: append([]byte(nil), req.Payload...)})
		}
		h.mu.Unlock()
		if fail {
			return fmt.Errorf("emit failed")
		}
		return nil
	case pluginabi.MethodHostStreamClose:
		req, ok := in.(streamCloseRequest)
		if !ok {
			return fmt.Errorf("unexpected stream close request type")
		}
		cc := closeCall{StreamID: req.StreamID, Error: req.Error, Detail: req.ErrorDetail}
		h.mu.Lock()
		h.downCloses = append(h.downCloses, cc)
		ch := h.downCloseCh
		h.mu.Unlock()
		if ch != nil {
			select {
			case ch <- cc:
			default:
			}
		}
		return nil
	default:
		return fmt.Errorf("unexpected host method %s", method)
	}
}

func (h *fakeHost) emittedPayloads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.emits))
	for _, e := range h.emits {
		out = append(out, string(e.Payload))
	}
	return out
}

func (h *fakeHost) closeCalls() []closeCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]closeCall(nil), h.downCloses...)
}

func (h *fakeHost) execCallsSnapshot() []execCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]execCall(nil), h.execCalls...)
}

func (h *fakeHost) streamOpenedSnapshot() []execCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]execCall(nil), h.streamOpened...)
}

func (h *fakeHost) emitsSnapshot() []emitCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]emitCall(nil), h.emits...)
}

func (h *fakeHost) upstreamClosesSnapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.upstreamCloses...)
}

func isolatePluginState(t *testing.T) {
	t.Helper()
	oldStrict := strictState
	strictState = newStrictStore(time.Now, 24*time.Hour, 1024)
	oldCurrent := current.Load()
	current.Store(nil)
	clearIntentCache()
	events.Lock()
	events.values = nil
	events.Unlock()
	t.Cleanup(func() {
		strictState = oldStrict
		current.Store(oldCurrent)
		clearIntentCache()
		events.Lock()
		events.values = nil
		events.Unlock()
	})
}

func mustSnapshot(t *testing.T, yaml string) *runtimeSnapshot {
	t.Helper()
	snap, err := compileSnapshot([]byte(yaml))
	if err != nil {
		t.Fatalf("compileSnapshot: %v", err)
	}
	return snap
}

func testExecRequest(model, body string, metadata map[string]any, headers http.Header) execRequest {
	return execRequest{
		ExecutorRequest: pluginapi.ExecutorRequest{
			Model: model, SourceFormat: "openai", Format: "openai",
			OriginalRequest: []byte(body), Headers: headers, Metadata: metadata,
		},
		StreamID:       "down-1",
		HostCallbackID: "cb-1",
	}
}

func jsonChunk(payload string) pluginapi.HostModelStreamReadResponse {
	return pluginapi.HostModelStreamReadResponse{Payload: []byte(payload)}
}

func hasCall(calls []execCall, model, provider, authID string) bool {
	for _, c := range calls {
		if c.Model == model && c.Provider == provider && c.AuthID == authID {
			return true
		}
	}
	return false
}

func bodyContains(body []byte, s string) bool {
	return strings.Contains(string(body), s)
}

var _ = router.Candidate{}
