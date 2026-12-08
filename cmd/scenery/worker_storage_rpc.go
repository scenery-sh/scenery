package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	appcfg "scenery.sh/internal/app"
	"scenery.sh/internal/contract"
	"scenery.sh/internal/storagefs"
	publicstorage "scenery.sh/storage"
)

type workerStorageRPCEnvelope struct {
	OK      bool               `json:"ok"`
	Result  any                `json:"result,omitempty"`
	Failure *storagefs.Failure `json:"failure,omitempty"`
}

func runWorkerStorageRPCCommand(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("usage: worker-storage-rpc <app_root> <method>")
	}
	appRoot, method := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
	raw, err := io.ReadAll(io.LimitReader(os.Stdin, (64<<10)+1))
	if err != nil {
		return writeWorkerStorageRPCEnvelope(nil, err)
	}
	result, rpcErr := executeWorkerStorageRPC(context.Background(), appRoot, method, raw)
	return writeWorkerStorageRPCEnvelope(result, rpcErr)
}

func writeWorkerStorageRPCEnvelope(result any, err error) error {
	env := workerStorageRPCEnvelope{OK: err == nil, Result: result}
	if err != nil {
		failure, ok := storagefs.DescribeError(err)
		if !ok {
			failure = storagefs.InternalFailure(err)
		}
		env.Failure = &failure
	}
	return json.NewEncoder(os.Stdout).Encode(env)
}

func workerStoragePlan(appRoot string) (*storageNamespacePlan, appcfg.Config, error) {
	if !filepath.IsAbs(appRoot) {
		return nil, appcfg.Config{}, fmt.Errorf("%w: selected dashboard app is unavailable", storagefs.ErrOwnership)
	}
	root, cfg, err := appcfg.DiscoverRoot(appRoot)
	if err != nil {
		return nil, cfg, err
	}
	plan, err := resolveStorageNamespacePlan(cfg, root, "")
	if err == nil {
		expected, pathErr := commandWorktreePaths(appRoot)
		if pathErr != nil {
			return nil, cfg, pathErr
		}
		if expected.Key != plan.Worktree.Key {
			return nil, cfg, storagefs.ErrOwnership
		}
	}
	return plan, cfg, err
}

func openWorkerStorage(ctx context.Context, appRoot string, req dashboardStorageRequest) (*storagefs.Store, storageResponseScope, io.Closer, error) {
	if strings.TrimSpace(req.AppID) == "" {
		return nil, storageResponseScope{}, nil, fmt.Errorf("%w: select a registered app", storagefs.ErrInvalid)
	}
	plan, cfg, err := workerStoragePlan(appRoot)
	if err != nil {
		return nil, storageResponseScope{}, nil, err
	}
	opts := storageCLIOptions{Store: req.Store, Tenant: req.Tenant}
	store, owner, err := storageStoreForCLI(ctx, cfg, plan, opts, false)
	if err != nil {
		return nil, storageResponseScope{}, nil, err
	}
	n, err := storagefs.Bind(plan.Root, plan.Binding, owner.Incarnation)
	if err != nil {
		return nil, storageResponseScope{}, nil, err
	}
	lease, err := n.HoldTask(ctx)
	if err != nil {
		return nil, storageResponseScope{}, nil, err
	}
	owner, err = plan.discover(ctx)
	if err == nil {
		err = checkDashboardStoragePin(plan, owner, req)
	}
	if err != nil {
		return nil, storageResponseScope{}, nil, errors.Join(err, lease.Close())
	}
	return store, storageScope(plan, owner, opts), lease, nil
}

func executeWorkerStorageRPC(ctx context.Context, appRoot, method string, raw []byte) (_ any, returnErr error) {
	if len(raw) > 64<<10 {
		return nil, fmt.Errorf("%w: storage request exceeds 64 KiB", storagefs.ErrInvalid)
	}
	if _, err := contract.DecodeJSONObject(raw); err != nil {
		return nil, fmt.Errorf("%w: malformed storage request", storagefs.ErrInvalid)
	}
	var req dashboardStorageRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("%w: malformed storage request", storagefs.ErrInvalid)
	}
	if strings.TrimSpace(req.AppID) == "" {
		return nil, fmt.Errorf("%w: select a registered app", storagefs.ErrInvalid)
	}
	if method == "storage/inspect" {
		plan, cfg, err := workerStoragePlan(appRoot)
		if err != nil {
			return nil, err
		}
		return buildInspectStorageResponse(ctx, plan, cfg, req.Stats)
	}
	store, scope, lease, err := openWorkerStorage(ctx, appRoot, req)
	if err != nil {
		return nil, err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
	switch method {
	case "storage/list":
		page, err := store.List(ctx, storagefs.ListOptions{Prefix: req.Prefix, Cursor: req.Cursor, Limit: req.Limit})
		if err != nil {
			return nil, err
		}
		return storageListResponse{cliPayloadIdentity: newCLIPayloadIdentity("scenery.storage.list"), Scope: scope, Page: *page}, nil
	case "storage/delete":
		if req.IfMatch == "" {
			return nil, fmt.Errorf("%w: deletion requires the displayed object version", storagefs.ErrPrecondition)
		}
		err := store.Delete(ctx, req.Key, storagefs.DeleteOptions{IfMatch: req.IfMatch})
		return storageDeleteResponse{cliPayloadIdentity: newCLIPayloadIdentity("scenery.storage.delete"), Scope: scope, Key: req.Key, Deleted: err == nil}, err
	case "storage/delete-preview":
		preview, err := store.PreviewDelete(ctx, req.Prefix)
		return storageDeleteResponse{cliPayloadIdentity: newCLIPayloadIdentity("scenery.storage.delete"), Scope: scope, Prefix: req.Prefix, DryRun: true, Preview: &preview}, err
	case "storage/delete-selection":
		result, err := store.ApplyDelete(ctx, req.Prefix, req.SelectionRevision)
		return storageDeleteResponse{cliPayloadIdentity: newCLIPayloadIdentity("scenery.storage.delete"), Scope: scope, Prefix: req.Prefix, Result: &result}, err
	default:
		return nil, fmt.Errorf("%w: unknown storage method", storagefs.ErrInvalid)
	}
}

const workerStorageHTTPProtocolVersion = 2

type workerStorageHTTPRequest struct {
	ProtocolVersion int                 `json:"protocol_version"`
	Method          string              `json:"method"`
	Query           string              `json:"query"`
	Headers         map[string][]string `json:"headers"`
	SessionID       string              `json:"session_id"`
	BaseAppID       string              `json:"base_app_id"`
}

type workerStorageHTTPResponse struct {
	Status  int                 `json:"status"`
	Headers map[string][]string `json:"headers"`
}

type streamHTTPResponseWriter struct {
	out     io.Writer
	headers http.Header
	wrote   bool
}

func (w *streamHTTPResponseWriter) Header() http.Header { return w.headers }

func (w *streamHTTPResponseWriter) WriteHeader(statusCode int) {
	if w.wrote {
		return
	}
	w.wrote = true
	meta := workerStorageHTTPResponse{Status: statusCode, Headers: w.headers}
	line, _ := json.Marshal(meta)
	_, _ = w.out.Write(append(line, '\n'))
}

func (w *streamHTTPResponseWriter) Write(p []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.out.Write(p)
}

func (w *streamHTTPResponseWriter) finish() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
}

// framedBodyReader decodes length-prefixed chunks (big-endian uint32) ended by
// a 0-length terminator. If the upstream HTTP upload aborts before sending the
// terminator, Read returns io.ErrUnexpectedEOF so storagefs.Store.Put aborts
// instead of committing truncated bytes.
type framedBodyReader struct {
	r    io.Reader
	rem  uint32
	done bool
}

func (f *framedBodyReader) Read(p []byte) (int, error) {
	if f.done {
		return 0, io.EOF
	}
	for f.rem == 0 {
		var hdr [4]byte
		if _, err := io.ReadFull(f.r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 {
			f.done = true
			return 0, io.EOF
		}
		f.rem = n
	}
	limit := len(p)
	if uint32(limit) > f.rem {
		limit = int(f.rem)
	}
	n, err := f.r.Read(p[:limit])
	f.rem -= uint32(n)
	if errors.Is(err, io.EOF) && f.rem > 0 {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func runWorkerStorageHTTPCommand(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: worker-storage-http-v2 <app_root>")
	}
	appRoot := strings.TrimSpace(args[0])
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	var meta workerStorageHTTPRequest
	if err := json.Unmarshal(bytes.TrimSpace(line), &meta); err != nil {
		return err
	}
	writer := &streamHTTPResponseWriter{out: os.Stdout, headers: http.Header{}}
	defer writer.finish()
	if meta.ProtocolVersion != workerStorageHTTPProtocolVersion {
		publicstorage.HTTPError(writer, fmt.Errorf("%w: unsupported storage transfer protocol version %d (want %d)", storagefs.ErrInvalid, meta.ProtocolVersion, workerStorageHTTPProtocolVersion))
		return nil
	}

	reqURL := &url.URL{Scheme: "http", Host: "localhost", Path: "/runtime/storage", RawQuery: meta.Query}
	req, err := http.NewRequestWithContext(context.Background(), meta.Method, reqURL.String(), io.NopCloser(&framedBodyReader{r: reader}))
	if err != nil {
		publicstorage.HTTPError(writer, err)
		return nil
	}
	for k, vals := range meta.Headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	if err := executeWorkerStorageHTTP(writer, req, appRoot, meta.SessionID, meta.BaseAppID); err != nil {
		publicstorage.HTTPError(writer, err)
	}
	return nil
}

func executeWorkerStorageHTTP(w http.ResponseWriter, req *http.Request, appRoot, sessionID, baseAppID string) (returnErr error) {
	query := req.URL.Query()
	allowed := map[string]bool{"app_id": true, "worktree_key": true, "incarnation": true, "generation": true, "store": true, "tenant": true, "key": true}
	for key, values := range query {
		if !allowed[key] || len(values) != 1 {
			return fmt.Errorf("%w: invalid storage transfer selector", storagefs.ErrInvalid)
		}
	}
	params := dashboardStorageRequest{
		AppID:       query.Get("app_id"),
		WorktreeKey: query.Get("worktree_key"),
		Incarnation: query.Get("incarnation"),
		Generation:  query.Get("generation"),
		Store:       query.Get("store"),
		Tenant:      query.Get("tenant"),
		Key:         query.Get("key"),
	}
	if params.AppID == "" {
		return fmt.Errorf("%w: select a registered app", storagefs.ErrInvalid)
	}
	if params.AppID != sessionID && (baseAppID == "" || params.AppID != baseAppID) {
		return fmt.Errorf("%w: selected dashboard app is unavailable", storagefs.ErrOwnership)
	}
	if err := storagefs.ValidateKey(params.Key); err != nil {
		return err
	}
	store, scope, lease, err := openWorkerStorage(req.Context(), appRoot, params)
	if err != nil {
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, lease.Close()) }()
	if req.Method == http.MethodPut {
		defer func() { _ = req.Body.Close() }()
		metadata, err := publicstorage.MetadataFromHeaders(req.Header)
		if err != nil {
			return err
		}
		opts := storagefs.PutOptions{
			ContentType: req.Header.Get("Content-Type"),
			Metadata:    metadata,
			IfMatch:     req.Header.Get("If-Match"),
			IfNoneMatch: req.Header.Get("If-None-Match") == "*",
		}
		if (!opts.IfNoneMatch && opts.IfMatch == "") || (req.Header.Get("If-None-Match") != "" && !opts.IfNoneMatch) {
			return fmt.Errorf("%w: upload requires create-only or an exact displayed version", storagefs.ErrPrecondition)
		}
		object, err := store.Put(req.Context(), params.Key, req.Body, opts)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/json")
		return writeStorageJSON(w, storageObjectResponse{
			cliPayloadIdentity: newCLIPayloadIdentity("scenery.storage.object"),
			Scope:              scope,
			Object:             *object,
		})
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(params.Key)}))
	return publicstorage.ServeObject(w, req, dashboardDownloadStore{Store: store, etag: req.Header.Get("If-Match")}, params.Key)
}
