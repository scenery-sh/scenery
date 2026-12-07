package workerabi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestServeStreamedInvocationAndObjectResponse(t *testing.T) {
	launch := Launch{
		Token: "0123456789abcdef0123456789abcdef",
		Identity: Identity{
			ABI:                    Version,
			Service:                "drive/service/drive",
			ContractRevision:       "rev-1",
			ImplementationRevision: "impl-1",
		},
	}

	rawUpload := bytes.Repeat([]byte("scenery-stream-chunk!"), 1024)
	var gotInput map[string]any

	handler := launch.Handler(func(_ context.Context, inv Invocation) (Result, error) {
		if err := json.Unmarshal(inv.Input, &gotInput); err != nil {
			t.Fatalf("unmarshal input: %v", err)
		}
		return Result{
			Outcome: json.RawMessage(`{"kind":"result","name":"success","value":{"ok":true}}`),
			ObjectRef: &ObjectRef{
				Store:        "storage",
				Key:          "maps/scene/scene.glb",
				CacheControl: "public, max-age=0, must-revalidate",
			},
		}, nil
	})

	meta, err := json.Marshal(Invocation{
		Service:   "drive/service/drive",
		Operation: "drive/operation/upload",
		Mode:      "direct",
		Context: InvocationContext{
			InvocationID:     "inv-1",
			Scope:            "scope-1",
			Generation:       1,
			ContractRevision: "rev-1",
		},
		Input: json.RawMessage(`{"bucket":"uploads","content":""}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	var framed bytes.Buffer
	_ = binary.Write(&framed, binary.BigEndian, uint32(len(meta)))
	framed.Write(meta)
	framed.Write(rawUpload)

	req := httptest.NewRequest(http.MethodPost, InvokePath, &framed)
	req.Header.Set("Authorization", "Bearer "+launch.Token)
	req.Header.Set("Content-Type", StreamMediaType)
	req.Header.Set(StreamSizeHeader, strconv.Itoa(len(rawUpload)))
	req.Header.Set(StreamFieldHeader, "content")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != ObjectMediaType {
		t.Fatalf("content-type = %q, want %q", rec.Header().Get("Content-Type"), ObjectMediaType)
	}
	decodedBytes, err := base64.StdEncoding.DecodeString(gotInput["content"].(string))
	if err != nil || !bytes.Equal(decodedBytes, rawUpload) {
		t.Fatalf("streamed binary field mismatch: err=%v len=%d", err, len(decodedBytes))
	}
	var objReply struct {
		Outcome json.RawMessage `json:"outcome"`
		Object  ObjectRef       `json:"object"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &objReply); err != nil {
		t.Fatalf("unmarshal object reply: %v", err)
	}
	if objReply.Object.Store != "storage" || objReply.Object.Key != "maps/scene/scene.glb" {
		t.Fatalf("unexpected object ref: %+v", objReply.Object)
	}
}

func TestServeStagedUploadInvocationContext(t *testing.T) {
	launch := Launch{
		Token: "0123456789abcdef0123456789abcdef",
		Identity: Identity{
			ABI:                    Version,
			Service:                "drive/service/drive",
			ContractRevision:       "rev-1",
			ImplementationRevision: "impl-1",
		},
	}
	wantStaged := &StagedObjectRef{
		StagingID:   "0123456789abcdef0123456789abcdef",
		Store:       "files",
		TenantID:    "tenant-1",
		Size:        1048576,
		SHA256:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ContentType: "model/gltf-binary",
		Filename:    "scene.glb",
	}
	var gotStaged *StagedObjectRef
	handler := launch.Handler(func(_ context.Context, inv Invocation) (Result, error) {
		gotStaged = inv.Context.StagedObject
		return Result{Outcome: json.RawMessage(`{"kind":"result","name":"ok","value":{}}`)}, nil
	})
	body, err := json.Marshal(Invocation{
		Service:   "drive/service/drive",
		Operation: "drive/operation/upload",
		Mode:      "direct",
		Context: InvocationContext{
			InvocationID:     "inv-staged",
			Scope:            "scope-staged",
			Generation:       1,
			ContractRevision: "rev-1",
			StagedObject:     wantStaged,
		},
		Input: json.RawMessage(`{"content":""}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, InvokePath, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+launch.Token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotStaged == nil || *gotStaged != *wantStaged {
		t.Fatalf("got staged = %+v, want %+v", gotStaged, wantStaged)
	}
}
