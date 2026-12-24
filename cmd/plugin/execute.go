package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"github.com/svcgv/magpie-router-group-in-cpa/internal/router"
)

type planExecution struct {
	host           hostCaller
	snap           *runtimeSnapshot
	req            execRequest
	facts          requestFacts
	catalog        router.CatalogSnapshot
	classifier     *classifyRuntime
	cancel         func() bool
	rootGroup      router.Group
	rootRef        string
	protocol       string
	plan           *router.Plan
	nested         *nestedStrictGuard
	currentGate    *nestedGate
	strictOnly     bool
	strictLeader   *strictLease
	strictExisting *strictLease
	pendingFirst   *router.Candidate
	turnKey        string
	sessionKey     string
	attempted      int
	downClosed     bool
}

func routeErrorCode(err error) string {
	if err == nil {
		return ""
	}
	type coder interface{ ErrorCode() string }
	if c, ok := err.(coder); ok {
		if code := strings.TrimSpace(c.ErrorCode()); code != "" {
			return code
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	return "internal_error"
}

func isCanceledErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "context canceled") || strings.Contains(s, "context deadline exceeded")
}

func asRouteError(err error) *pluginabi.Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*pluginabi.Error); ok {
		return e
	}
	if routeErrorCode(err) == "canceled" {
		return errCanceled
	}
	return pluginabi.NewError("internal_error", "路由执行失败", 500)
}

func stablePlanError(err error) *pluginabi.Error {
	if err == nil {
		return nil
	}
	if e, ok := err.(*pluginabi.Error); ok {
		return e
	}
	if issues := router.Issues(err); len(issues) > 0 {
		return pluginabi.NewError(issues[0].Code, issues[0].Message, 409)
	}
	return pluginabi.NewError("group_unavailable", "路由组不可用", 409)
}

func hostContextDone(host hostCaller, callbackID string) bool {
	if host == nil || strings.TrimSpace(callbackID) == "" {
		return false
	}
	var resp pluginapi.HostContextDoneResponse
	if err := host.Do(pluginabi.MethodHostContextDone, pluginapi.HostContextDoneRequest{HostCallbackID: callbackID}, &resp, false); err != nil {
		return false
	}
	return resp.Done
}

func cancelCheck(host hostCaller, callbackID string) func() bool {
	return func() bool { return hostContextDone(host, callbackID) }
}

func buildHostRequest(req execRequest, c router.Candidate, stream bool, protocol string) (hostRequest, bool, error) {
	body := req.OriginalRequest
	if len(body) == 0 {
		body = req.Payload
	}
	doc := ojson.NewDoc(body)
	if err := doc.Set("model", c.Model); err != nil {
		return hostRequest{}, false, err
	}
	outBody := doc.Bytes()
	applied := false
	if c.Effort != "" && c.Effort != "off" {
		if rewritten, ok := RewriteEffort(outBody, protocol, c.Effort); ok {
			outBody = rewritten
			applied = true
		}
	}
	format := req.SourceFormat
	if format == "" {
		format = req.Format
	}
	scope := callerScopeOf(req)
	return hostRequest{HostModelExecutionRequest: pluginapi.HostModelExecutionRequest{
		EntryProtocol:  format,
		ExitProtocol:   format,
		Model:          c.Model,
		Stream:         stream,
		Body:           outBody,
		Headers:        req.Headers,
		Query:          req.Query,
		Alt:            req.Alt,
		ForcedProvider: c.Provider,
		AuthID:         c.AuthID,
		CallerScope:    scope,
	}, HostCallbackID: req.HostCallbackID}, applied, nil
}

// makeRequest is the historical helper retained for draft.go and tests.
func makeRequest(req execRequest, m router.Member, stream bool) (hostRequest, error) {
	c := router.Candidate{Model: m.Model, Provider: m.Provider, AuthID: m.AuthID, BoundAccount: m.AuthID != ""}
	hr, _, err := buildHostRequest(req, c, stream, normalizeProtocol(req.SourceFormat))
	return hr, err
}

func retryStatus(code int) bool {
	return code == 408 || code == 429 || code == 500 || code == 502 || code == 503 || code == 504
}

func retryableString(s string) bool {
	s = strings.ToLower(s)
	for _, v := range []string{"408", "429", "500", "502", "503", "504", "timeout", "unavailable", "overloaded"} {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}

func retryable(err error) bool {
	if err == nil || isCanceledErr(err) {
		return false
	}
	type status interface{ StatusCode() int }
	if e, ok := err.(status); ok && e.StatusCode() != 0 {
		return retryStatus(e.StatusCode())
	}
	return retryableString(err.Error())
}

func isCandidateUnavailable(err error) bool {
	if err == nil {
		return false
	}
	switch strings.ToLower(routeErrorCode(err)) {
	case "account_unavailable", "no_available_account", "no_auth_available", "auth_not_found", "credential_unavailable", "credential_not_found", "account_not_found", "invalid_auth_id", "daily_credit_limit":
		return true
	}
	return candidateUnavailableString(err.Error())
}

func candidateUnavailableString(s string) bool {
	s = strings.ToLower(s)
	for _, phrase := range []string{
		"daily_credit_limit", "no available account", "no available auth", "no auth available",
		"auth not found", "account unavailable", "account not found",
		"credential not found", "credential unavailable", "invalid auth id", "pinned auth",
	} {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}

func stableHostFailure(err error, status int) *pluginabi.Error {
	if status == 0 && err != nil {
		type statusCoder interface{ StatusCode() int }
		if e, ok := err.(statusCoder); ok {
			status = e.StatusCode()
		}
	}
	if status >= 400 {
		return pluginabi.NewError("upstream_error", fmt.Sprintf("upstream returned HTTP %d", status), 502)
	}
	return pluginabi.NewError("upstream_error", "upstream request failed", 502)
}

func wrapStrictFailure(err *pluginabi.Error) *pluginabi.Error {
	if err == nil {
		return nil
	}
	if routeErrorCode(err) == "canceled" {
		return errCanceled
	}
	if routeErrorCode(err) == "strict_session_required" || routeErrorCode(err) == "strict_account_required" || routeErrorCode(err) == "strict_target_unavailable" || routeErrorCode(err) == "strict_session_limit" {
		return err
	}
	return pluginabi.NewError("strict_upstream_failed", "严格绑定目标的请求失败", 502)
}

func prepareExecution(host hostCaller, snap *runtimeSnapshot, req execRequest) (*planExecution, error) {
	if snap == nil || snap.engine == nil {
		return nil, pluginabi.NewError("not_configured", "router not configured", 503)
	}
	g, ok := snap.engine.Group(req.Model)
	if !ok {
		return nil, pluginabi.NewError("group_unavailable", "路由组不可用", 409)
	}
	pf := FactsFromRequest(req)
	cat := executionCatalog(host)
	cancel := cancelCheck(host, req.HostCallbackID)
	budget := newClassifyBudget(defaultClassifyBudget)
	cr := newClassifyRuntime(host, req, snap.engine, pf, cat, snap.intent, cancel, budget)
	cr.usage = snap.usage
	cr.rootRef = req.Model
	ex := &planExecution{
		host: host, snap: snap, req: req, facts: pf, catalog: cat, classifier: cr,
		cancel: cancel, rootGroup: g, rootRef: req.Model, protocol: pf.Protocol,
	}
	aff := parseAffinity(g.Affinity)
	if aff == affinityStrict {
		scope, session, ok := strictIdentity(req)
		if !ok {
			return nil, errStrictSessionRequired
		}
		domain := strictDomain(scope, session, []string{req.Model})
		lease, err := strictState.acquire(domain, cancel)
		if err != nil {
			return nil, err
		}
		if lease.binding != nil {
			cand, found := validateStrictTarget(snap.engine, req.Model, *lease.binding, pf.Facts, cat, snap.usage.Lookup)
			if !found {
				return nil, errStrictTargetUnavailable
			}
			ex.strictOnly = true
			ex.strictExisting = lease
			ex.pendingFirst = &cand
			return ex, nil
		}
		plan, err := snap.engine.Plan(req.Model, router.PlanOptions{
			Facts: pf.Facts, Catalog: cat, Decide: cr.decide, Usage: snap.usage.Lookup, Live: true, Purpose: router.PurposeSend,
		})
		if err != nil {
			lease.release()
			return nil, stablePlanError(err)
		}
		c, ok := plan.Next()
		if !ok {
			lease.release()
			return nil, errStrictTargetUnavailable
		}
		if !c.BoundAccount || c.Provider == "" || c.AuthID == "" {
			lease.release()
			return nil, errStrictAccountRequired
		}
		ex.strictOnly = true
		ex.strictLeader = lease
		ex.plan = plan
		ex.pendingFirst = &c
		return ex, nil
	}

	var hold *router.HoldTarget
	scope := cr.scope
	session := cr.session
	reliable := reliableSessionID(req)
	if aff == affinityTurn && scope != "" && session != "" && pf.HasTurnHistory && pf.TurnDigest != "" && snap.continuity != nil {
		ex.turnKey = snap.continuity.turnKey(scope, session, req.Model, pf.TurnDigest, pf.UserCount)
		if t, ok := snap.continuity.lookupTurn(ex.turnKey); ok {
			tc := t
			hold = &tc
		}
	}
	if aff == affinitySession && scope != "" && session != "" && snap.continuity != nil {
		ex.sessionKey = snap.continuity.sessionKey(scope, session, req.Model)
		if t, ok := snap.continuity.lookupSession(ex.sessionKey); ok {
			tc := t
			hold = &tc
		}
	}
	plan, err := snap.engine.Plan(req.Model, router.PlanOptions{
		Facts: pf.Facts, Catalog: cat, Decide: cr.decide, Usage: snap.usage.Lookup, Live: true, Purpose: router.PurposeSend, Hold: hold,
	})
	if err != nil {
		return nil, stablePlanError(err)
	}
	ex.plan = plan
	ex.nested = newNestedStrictGuard(strictState, snap.engine, pf.Facts, cat, scope, reliable)
	return ex, nil
}

func (ex *planExecution) next() (router.Candidate, bool, error) {
	if ex.strictOnly {
		if ex.pendingFirst != nil {
			c := *ex.pendingFirst
			ex.pendingFirst = nil
			return c, true, nil
		}
		return router.Candidate{}, false, nil
	}
	for {
		if ex.plan == nil {
			return router.Candidate{}, false, nil
		}
		c, ok := ex.plan.Next()
		if !ok {
			if err := ex.nested.finish(); err != nil {
				return router.Candidate{}, false, err
			}
			return router.Candidate{}, false, nil
		}
		if ex.nested == nil {
			return c, true, nil
		}
		gate, err := ex.nested.prepare(c, ex.cancel)
		if err != nil {
			return router.Candidate{}, false, err
		}
		if gate.skip {
			continue
		}
		ex.currentGate = gate
		return c, true, nil
	}
}

// beginFlight reserves an estimate of the request's tokens until the upstream
// attempt finishes. It is used only for pause-amount concurrency checks; the
// authoritative count comes later from CPA's usage callback.
func (ex *planExecution) beginFlight(c router.Candidate) func() {
	if ex == nil || ex.snap == nil || ex.snap.usage == nil {
		return func() {}
	}
	body := ex.req.OriginalRequest
	if len(body) == 0 {
		body = ex.req.Payload
	}
	return ex.snap.usage.BeginFlight(c.Provider, c.Model, int64((len(body)+3)/4))
}

func (ex *planExecution) releasePending() {
	if ex.strictLeader != nil {
		ex.strictLeader.release()
		ex.strictLeader = nil
	}
	if ex.currentGate != nil {
		ex.currentGate.fail()
		ex.currentGate = nil
	}
}

func (ex *planExecution) hasStrictGate() bool {
	return ex.currentGate != nil && ex.currentGate.hasStrict()
}

func (ex *planExecution) abortCandidate() {
	if ex.currentGate != nil {
		ex.currentGate.fail()
		ex.currentGate = nil
	}
	if ex.strictLeader != nil {
		ex.strictLeader.release()
		ex.strictLeader = nil
	}
}

func (ex *planExecution) strictCommitAllowed(c router.Candidate) bool {
	cur := current.Load()
	if cur == nil || cur == ex.snap || cur.engine == nil || cur.generation <= ex.snap.generation {
		return true
	}
	target := candidateStrictTarget(c)
	_, ok := validateStrictTarget(cur.engine, ex.rootRef, target, ex.facts.Facts, ex.catalog, ex.snap.usage.Lookup)
	return ok
}

func (ex *planExecution) commitSuccess(c router.Candidate) {
	hasStrict := ex.strictLeader != nil || ex.strictExisting != nil || (ex.currentGate != nil && ex.currentGate.hasStrict())
	strictOK := true
	if hasStrict {
		strictOK = ex.strictCommitAllowed(c)
	}
	if !strictOK {
		// This request was planned on an older snapshot. A newer snapshot no
		// longer accepts the bound path, so finish the request legally but
		// never write or extend a strict binding from the stale generation.
		ex.abortCandidate()
		ex.strictExisting = nil
	} else {
		if ex.strictLeader != nil {
			ex.strictLeader.commit(candidateStrictTarget(c))
			ex.strictLeader = nil
		} else if ex.strictExisting != nil {
			ex.strictExisting.touch()
		}
		if ex.currentGate != nil {
			ex.currentGate.success(c)
			ex.currentGate = nil
		}
	}
	if ex.snap != nil && ex.snap.continuity != nil {
		if ex.turnKey != "" {
			ex.snap.continuity.commitTurn(ex.turnKey, candidateNonStrictTarget(c))
		}
		if ex.sessionKey != "" {
			ex.snap.continuity.commitSession(ex.sessionKey, candidateNonStrictTarget(c))
		}
	}
}

func (ex *planExecution) eventIntent() string {
	if ex.classifier == nil {
		return ""
	}
	return ex.classifier.rootIntent
}

func (ex *planExecution) recordSuccess(c router.Candidate) {
	recordRouteEvent(routeEvent{
		Group: ex.req.Model, Intent: ex.eventIntent(), Model: c.Model, Provider: c.Provider,
		Path: append([]string(nil), c.Path...), Reason: c.Reason, Status: "success",
		Fallback: ex.attempted > 1, Effort: c.Effort,
	})
}

func (ex *planExecution) recordFailure(c *router.Candidate, status string, err *pluginabi.Error) {
	ev := routeEvent{Group: ex.req.Model, Intent: ex.eventIntent(), Status: status, Fallback: ex.attempted > 1}
	if c != nil {
		ev.Model = c.Model
		ev.Provider = c.Provider
		ev.Path = append([]string(nil), c.Path...)
		ev.Reason = c.Reason
		ev.Effort = c.Effort
	}
	if err != nil {
		ev.ErrorCode = err.Code
	}
	recordRouteEvent(ev)
}

func recordPrepareFailure(req execRequest, err error) {
	status := "failed"
	if routeErrorCode(err) == "canceled" {
		status = "canceled"
	}
	recordRouteEvent(routeEvent{Group: req.Model, Status: status, ErrorCode: routeErrorCode(err)})
}

func executeNonStream(host hostCaller, snap *runtimeSnapshot, req execRequest) (pluginapi.ExecutorResponse, error) {
	ex, err := prepareExecution(host, snap, req)
	if err != nil {
		recordPrepareFailure(req, err)
		return pluginapi.ExecutorResponse{}, asRouteError(err)
	}
	defer ex.releasePending()
	var lastCandidate *router.Candidate
	var lastErr *pluginabi.Error
	for {
		c, ok, err := ex.next()
		if err != nil {
			ex.releasePending()
			e := asRouteError(err)
			ex.recordFailure(lastCandidate, "failed", e)
			return pluginapi.ExecutorResponse{}, e
		}
		if !ok {
			break
		}
		if ex.cancel() {
			ex.releasePending()
			ex.recordFailure(&c, "canceled", errCanceled)
			return pluginapi.ExecutorResponse{}, errCanceled
		}
		ex.attempted++
		cc := c
		lastCandidate = &cc
		hostReq, _, buildErr := buildHostRequest(req, c, false, ex.protocol)
		if buildErr != nil {
			ex.abortCandidate()
			e := pluginabi.NewError("invalid_request", "无法构造上游请求", 400)
			ex.recordFailure(lastCandidate, "failed", e)
			return pluginapi.ExecutorResponse{}, e
		}
		var out pluginapi.HostModelExecutionResponse
		release := ex.beginFlight(c)
		callErr := host.Do(pluginabi.MethodHostModelExecute, hostReq, &out, false)
		release()
		if callErr != nil {
			if ex.cancel() || isCanceledErr(callErr) {
				ex.releasePending()
				ex.recordFailure(lastCandidate, "canceled", errCanceled)
				return pluginapi.ExecutorResponse{}, errCanceled
			}
			strict := ex.strictOnly || ex.hasStrictGate()
			if strict {
				ex.abortCandidate()
				e := wrapStrictFailure(stableHostFailure(callErr, 0))
				ex.recordFailure(lastCandidate, "failed", e)
				return pluginapi.ExecutorResponse{}, e
			}
			if ex.currentGate != nil {
				ex.currentGate.fail()
				ex.currentGate = nil
			}
			lastErr = stableHostFailure(callErr, 0)
			if retryable(callErr) || isCandidateUnavailable(callErr) {
				continue
			}
			ex.recordFailure(lastCandidate, "failed", lastErr)
			return pluginapi.ExecutorResponse{}, lastErr
		}
		if out.StatusCode >= 400 {
			strict := ex.strictOnly || ex.hasStrictGate()
			stable := stableHostFailure(nil, out.StatusCode)
			if strict {
				ex.abortCandidate()
				e := wrapStrictFailure(stable)
				ex.recordFailure(lastCandidate, "failed", e)
				return pluginapi.ExecutorResponse{}, e
			}
			if ex.currentGate != nil {
				ex.currentGate.fail()
				ex.currentGate = nil
			}
			lastErr = stable
			if retryStatus(out.StatusCode) {
				continue
			}
			ex.recordFailure(lastCandidate, "failed", lastErr)
			return pluginapi.ExecutorResponse{}, lastErr
		}
		ex.commitSuccess(c)
		ex.recordSuccess(c)
		return pluginapi.ExecutorResponse{Payload: out.Body, Headers: out.Headers}, nil
	}
	ex.releasePending()
	if ex.attempted == 0 || (ex.strictOnly && ex.attempted == 0) {
		e := pluginabi.NewError("group_unavailable", fmt.Sprintf("group %s has no available members", strings.TrimPrefix(req.Model, "group/")), 503)
		ex.recordFailure(lastCandidate, "failed", e)
		return pluginapi.ExecutorResponse{}, e
	}
	_ = lastErr
	e := pluginabi.NewError("all_members_failed", "all group members failed", 502)
	ex.recordFailure(lastCandidate, "failed", e)
	return pluginapi.ExecutorResponse{}, e
}

type streamEmitRequest struct {
	StreamID    string           `json:"stream_id"`
	Payload     []byte           `json:"payload,omitempty"`
	Error       string           `json:"error,omitempty"`
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
}

type streamCloseRequest struct {
	StreamID    string           `json:"stream_id"`
	Error       string           `json:"error,omitempty"`
	ErrorDetail *pluginabi.Error `json:"error_detail,omitempty"`
}

func emitStream(host hostCaller, streamID string, payload []byte) error {
	return host.Do(pluginabi.MethodHostStreamEmit, streamEmitRequest{StreamID: streamID, Payload: payload}, nil, true)
}

func closeUpstreamStream(host hostCaller, streamID string) {
	if host == nil || strings.TrimSpace(streamID) == "" {
		return
	}
	_ = host.Do(pluginabi.MethodHostModelStreamClose, pluginapi.HostModelStreamCloseRequest{StreamID: streamID}, nil, false)
}

func (ex *planExecution) closeDownstream(err *pluginabi.Error) {
	if ex.downClosed {
		return
	}
	ex.downClosed = true
	if strings.TrimSpace(ex.req.StreamID) == "" {
		return
	}
	req := streamCloseRequest{StreamID: ex.req.StreamID}
	if err != nil {
		req.Error = err.Message
		req.ErrorDetail = err
	}
	_ = ex.host.Do(pluginabi.MethodHostStreamClose, req, nil, true)
}

func startStream(host hostCaller, snap *runtimeSnapshot, req execRequest) error {
	if strings.TrimSpace(req.StreamID) == "" {
		return pluginabi.NewError("invalid_request", "missing stream id", 400)
	}
	ex, err := prepareExecution(host, snap, req)
	if err != nil {
		recordPrepareFailure(req, err)
		return asRouteError(err)
	}
	first, ok, err := ex.next()
	if err != nil {
		ex.releasePending()
		e := asRouteError(err)
		ex.recordFailure(nil, "failed", e)
		return e
	}
	if !ok {
		ex.releasePending()
		e := pluginabi.NewError("group_unavailable", fmt.Sprintf("group %s has no available members", strings.TrimPrefix(req.Model, "group/")), 503)
		ex.recordFailure(nil, "failed", e)
		return e
	}
	go ex.runStream(first)
	return nil
}

type streamOutcome struct {
	success   bool
	empty     bool
	retryable bool
	err       *pluginabi.Error
}

func retryableReadError(err error, text string) bool {
	if err != nil && (retryable(err) || isCandidateUnavailable(err)) {
		return true
	}
	if strings.TrimSpace(text) != "" && (retryableString(text) || candidateUnavailableString(text)) {
		return true
	}
	return false
}

func (ex *planExecution) streamAttempt(c router.Candidate) streamOutcome {
	hostReq, _, buildErr := buildHostRequest(ex.req, c, true, ex.protocol)
	if buildErr != nil {
		return streamOutcome{err: pluginabi.NewError("invalid_request", "无法构造上游请求", 400)}
	}
	if ex.cancel() {
		return streamOutcome{err: errCanceled}
	}
	release := ex.beginFlight(c)
	defer release()
	var out pluginapi.HostModelStreamResponse
	callErr := ex.host.Do(pluginabi.MethodHostModelExecuteStream, hostReq, &out, false)
	if callErr != nil {
		if ex.cancel() || isCanceledErr(callErr) {
			return streamOutcome{err: errCanceled}
		}
		return streamOutcome{retryable: retryable(callErr) || isCandidateUnavailable(callErr), err: stableHostFailure(callErr, 0)}
	}
	upID := strings.TrimSpace(out.StreamID)
	if out.StatusCode >= 400 {
		if upID != "" {
			closeUpstreamStream(ex.host, upID)
		}
		return streamOutcome{retryable: retryStatus(out.StatusCode), err: stableHostFailure(nil, out.StatusCode)}
	}
	if upID == "" {
		return streamOutcome{retryable: false, err: pluginabi.NewError("upstream_stream_unavailable", "上游未返回流句柄", 502)}
	}
	upClosed := false
	closeUp := func() {
		if !upClosed {
			upClosed = true
			closeUpstreamStream(ex.host, upID)
		}
	}
	defer closeUp()

	delivered := false
	var buffer [][]byte
	bufferedBytes := 0
	const maxStreamBuffer = 1 << 20
	flush := func(payload []byte) bool {
		for _, b := range buffer {
			if err := emitStream(ex.host, ex.req.StreamID, b); err != nil {
				return false
			}
		}
		buffer = nil
		bufferedBytes = 0
		if payload != nil {
			if err := emitStream(ex.host, ex.req.StreamID, payload); err != nil {
				return false
			}
		}
		return true
	}
	for {
		if ex.cancel() {
			return streamOutcome{err: errCanceled}
		}
		var chunk pluginapi.HostModelStreamReadResponse
		readErr := ex.host.Do(pluginabi.MethodHostModelStreamRead, pluginapi.HostModelStreamReadRequest{StreamID: upID}, &chunk, false)
		if readErr != nil || chunk.Error != "" {
			if ex.cancel() || isCanceledErr(readErr) {
				return streamOutcome{err: errCanceled}
			}
			retry := retryableReadError(readErr, chunk.Error)
			if delivered {
				return streamOutcome{retryable: false, err: pluginabi.NewError("upstream_stream_error", "上游流中断", 502)}
			}
			return streamOutcome{retryable: retry, err: pluginabi.NewError("upstream_stream_error", "上游流中断", 502)}
		}
		if len(chunk.Payload) > 0 {
			if !delivered {
				if streamPayloadHasContent(chunk.Payload, ex.protocol) {
					if !flush(chunk.Payload) {
						return streamOutcome{retryable: false, err: pluginabi.NewError("stream_emit_failed", "向客户端发送流失败", 502)}
					}
					delivered = true
					ex.commitSuccess(c)
				} else {
					buffer = append(buffer, append([]byte(nil), chunk.Payload...))
					bufferedBytes += len(chunk.Payload)
					if bufferedBytes > maxStreamBuffer {
						if !flush(nil) {
							return streamOutcome{retryable: false, err: pluginabi.NewError("stream_emit_failed", "向客户端发送流失败", 502)}
						}
						delivered = true
						ex.commitSuccess(c)
					}
				}
			} else {
				if err := emitStream(ex.host, ex.req.StreamID, chunk.Payload); err != nil {
					return streamOutcome{retryable: false, err: pluginabi.NewError("stream_emit_failed", "向客户端发送流失败", 502)}
				}
			}
		}
		if chunk.Done {
			if !delivered {
				return streamOutcome{success: true, empty: true}
			}
			return streamOutcome{success: true}
		}
	}
}

func (ex *planExecution) runStream(first router.Candidate) {
	defer func() {
		if p := recover(); p != nil {
			ex.releasePending()
			ex.recordFailure(nil, "failed", pluginabi.NewError("internal_error", "stream routing failed", 500))
			ex.closeDownstream(pluginabi.NewError("internal_error", "stream routing failed", 500))
		}
	}()
	c := first
	var finalErr *pluginabi.Error
	var finalCandidate *router.Candidate
	status := "failed"
	for {
		if ex.cancel() {
			ex.releasePending()
			finalErr = errCanceled
			status = "canceled"
			break
		}
		ex.attempted++
		cc := c
		finalCandidate = &cc
		outcome := ex.streamAttempt(c)
		if outcome.success {
			status = "success"
			finalErr = nil
			break
		}
		if routeErrorCode(outcome.err) == "canceled" {
			ex.releasePending()
			finalErr = errCanceled
			status = "canceled"
			break
		}
		strict := ex.strictOnly || ex.hasStrictGate()
		if strict {
			ex.releasePending()
			finalErr = wrapStrictFailure(outcome.err)
			break
		}
		if ex.currentGate != nil {
			ex.currentGate.fail()
			ex.currentGate = nil
		}
		if outcome.retryable && !ex.cancel() {
			next, ok, err := ex.next()
			if err != nil {
				finalErr = asRouteError(err)
				break
			}
			if ok {
				c = next
				continue
			}
			finalErr = pluginabi.NewError("all_members_failed", "all group members failed", 502)
			break
		}
		finalErr = asRouteError(outcome.err)
		break
	}
	ex.releasePending()
	ev := routeEvent{Group: ex.req.Model, Intent: ex.eventIntent(), Status: status, Fallback: ex.attempted > 1}
	if finalCandidate != nil {
		ev.Model = finalCandidate.Model
		ev.Provider = finalCandidate.Provider
		ev.Path = append([]string(nil), finalCandidate.Path...)
		ev.Reason = finalCandidate.Reason
		ev.Effort = finalCandidate.Effort
	}
	if finalErr != nil {
		ev.ErrorCode = finalErr.Code
	}
	recordRouteEvent(ev)
	ex.closeDownstream(finalErr)
}
