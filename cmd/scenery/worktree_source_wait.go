package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"scenery.sh/internal/app"
)

const sourceWaitHandoffRetryInterval = 50 * time.Millisecond

// worktreeRuntimeCall sends one development runtime RPC call to the verified
// owner of the app root's single running session and decodes its result. The
// session's app_id is added to params.
func worktreeRuntimeCall(ctx context.Context, appRoot, method string, params map[string]any, result any) error {
	start, err := resolveAppRoot(appRoot)
	if err != nil {
		return err
	}
	root, _, err := app.DiscoverRoot(start)
	if err != nil {
		return err
	}
	client, err := commandWorktreeClient(ctx, root)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	health, err := client.Health(ctx)
	if err != nil {
		return err
	}
	sessions, err := client.List(ctx, root)
	if err != nil {
		return err
	}
	if len(sessions) != 1 || sessions[0].AppRoot != root {
		return fmt.Errorf("failed_precondition: %s requires one running scenery up session for %s", method, root)
	}
	backend := health.DashboardBackend
	if backend.Network != "tcp" || backend.Addr == "" {
		return fmt.Errorf("failed_precondition: the worktree runtime control backend is unavailable")
	}
	conn, response, err := websocket.DefaultDialer.DialContext(ctx, "ws://"+backend.Addr+"/__scenery", nil)
	if response != nil && response.Body != nil {
		defer func() { _ = response.Body.Close() }()
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := conn.SetWriteDeadline(deadline); err != nil {
			return err
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return err
		}
	}
	params["app_id"] = sessions[0].SessionID
	encoded, err := json.Marshal(params)
	if err != nil {
		return err
	}
	if err := conn.WriteJSON(rpcRequest{JSONRPC: "2.0", ID: "cli-call", Method: method, Params: encoded}); err != nil {
		return err
	}
	for {
		var answer struct {
			ID     string          `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *rpcError       `json:"error"`
		}
		if err := conn.ReadJSON(&answer); err != nil {
			return err
		}
		if answer.ID != "cli-call" {
			continue
		}
		if answer.Error != nil {
			return fmt.Errorf("failed_precondition: development runtime %s: %s", method, answer.Error.Message)
		}
		return json.Unmarshal(answer.Result, result)
	}
}

// isSourceWaitHandoffError reports whether a wait call failed due to a
// transient standby-to-kernel handoff or host restart rather than a terminal
// precondition or protocol error.
func isSourceWaitHandoffError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if websocket.IsCloseError(err,
		websocket.CloseServiceRestart,
		websocket.CloseGoingAway,
		websocket.CloseAbnormalClosure,
	) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr)
}

// waitForWorktreeSource asks the running session to wait until the source as
// it is now is served, transparently continuing across a standby-to-kernel
// listener handoff within the same target snapshot and timeout budget.
func waitForWorktreeSource(ctx context.Context, appRoot string, timeout time.Duration) (runtimeSourceWait, error) {
	if timeout <= 0 {
		timeout = defaultSourceWaitTimeout
	}
	timeout = min(timeout, maxSourceWaitTimeout)
	ctx, cancel := context.WithTimeout(ctx, timeout+10*time.Second)
	defer cancel()
	root, err := resolveStatusAppRoot(appRoot)
	if err != nil {
		return runtimeSourceWait{}, err
	}
	return waitForWorktreeSourceWith(ctx, root, timeout, sourceWaitHandoffRetryInterval, func(callCtx context.Context, remaining time.Duration) (runtimeSourceWait, error) {
		var result runtimeSourceWait
		endpoint, found, err := readWorkerDevEndpoint(root)
		if err != nil {
			return result, err
		}
		if found {
			err = readWorkerSourceStatus(callCtx, endpoint, remaining, &result)
		} else {
			err = worktreeRuntimeCall(callCtx, root, "wait", map[string]any{"timeout_ms": remaining.Milliseconds()}, &result)
		}
		return result, err
	})
}

func waitForWorktreeSourceWith(
	ctx context.Context,
	root string,
	timeout time.Duration,
	retryInterval time.Duration,
	attempt func(context.Context, time.Duration) (runtimeSourceWait, error),
) (runtimeSourceWait, error) {
	started := time.Now()
	deadline := started.Add(timeout)
	if retryInterval <= 0 {
		retryInterval = sourceWaitHandoffRetryInterval
	}
	var target string
	var targetSnap fileSnapshot
	if scanned, err := scanSourceSnapshot(root, fileSnapshot{}); err == nil {
		targetSnap = scanned
		target = snapshotFingerprint(scanned)
	}
	want := newCLIPayloadIdentity(devRuntimeWaitKind)
	reconnected := false
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return runtimeSourceWait{
				cliPayloadIdentity:         want,
				TargetSourceSnapshotDigest: target,
				SourceFreshness:            "unknown",
			}.finish(started, "timeout")
		}
		if reconnected && target != "" {
			if currentSnap, scanErr := scanWatchedFilesReusing(root, targetSnap); scanErr == nil {
				if current := snapshotFingerprint(currentSnap); current != target {
					return runtimeSourceWait{
						cliPayloadIdentity:          want,
						TargetSourceSnapshotDigest:  target,
						CurrentSourceSnapshotDigest: current,
						SourceFreshness:             "stale",
					}.finish(started, "superseded")
				}
			}
		}
		callTimeout := min(max(remaining, time.Millisecond), maxSourceWaitTimeout)
		result, err := attempt(ctx, callTimeout)
		if err == nil {
			if result.cliPayloadIdentity != want {
				return runtimeSourceWait{}, fmt.Errorf("failed_precondition: the running scenery up answered %s %s, not %s %s; restart it with this Scenery", result.Kind, result.SchemaRevision, want.Kind, want.SchemaRevision)
			}
			if reconnected && target != "" {
				if currentSnap, scanErr := scanWatchedFilesReusing(root, targetSnap); scanErr == nil {
					if current := snapshotFingerprint(currentSnap); current != target {
						return runtimeSourceWait{
							cliPayloadIdentity:          want,
							TargetSourceSnapshotDigest:  target,
							CurrentSourceSnapshotDigest: current,
							SourceFreshness:             "stale",
						}.finish(started, "superseded")
					}
				}
			}
			if reconnected {
				if elapsed := time.Since(started).Milliseconds(); elapsed > result.WaitedMS {
					result.WaitedMS = elapsed
				}
			}
			return result, nil
		}
		if ctx.Err() != nil || !isSourceWaitHandoffError(err) {
			return result, err
		}
		reconnected = true
		wait := min(retryInterval, time.Until(deadline))
		if wait <= 0 {
			return runtimeSourceWait{
				cliPayloadIdentity:         want,
				TargetSourceSnapshotDigest: target,
				SourceFreshness:            "unknown",
			}.finish(started, "timeout")
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return runtimeSourceWait{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// runWorktreeSourceWait reports the scenery.dev-runtime.wait result of the app
// root's running session. Every outcome other than served exits 3.
func runWorktreeSourceWait(ctx context.Context, stdout io.Writer, opts statusOptions) error {
	result, err := waitForWorktreeSource(ctx, opts.AppRoot, opts.Timeout)
	if err != nil {
		return err
	}
	if opts.JSON {
		if err := writeCLIJSON(stdout, result); err != nil {
			return err
		}
	} else {
		writeSourceWaitText(stdout, result)
	}
	if !result.OK {
		return &silentCLIError{err: fmt.Errorf("source wait ended %s", result.Outcome), code: 3}
	}
	return nil
}
