package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestDevMCPEndpointSurfacesInBannerAndDescriptor(t *testing.T) {
	raw, err := json.Marshal(workerDevEndpoint{
		Root:      "/tmp/app",
		Socket:    "/tmp/control.sock",
		Control:   "/tmp/control.sock",
		Token:     "secret",
		SessionID: "sess-1",
		DevMCPURL: "http://127.0.0.1:43210/mcp",
	})
	if err != nil {
		t.Fatalf("marshal workerDevEndpoint: %v", err)
	}
	var decoded workerDevEndpoint
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal workerDevEndpoint: %v", err)
	}
	if decoded.DevMCPURL != "http://127.0.0.1:43210/mcp" {
		t.Fatalf("expected dev_mcp_url to round-trip, got %q", decoded.DevMCPURL)
	}

	var humanOut bytes.Buffer
	human := newRunConsole(&humanOut, &bytes.Buffer{}, false, false, "shop", "/tmp/app")
	human.Banner(runURLs{
		API:    "http://127.0.0.1:4100",
		DevMCP: "http://127.0.0.1:43210/mcp",
	})
	if !strings.Contains(humanOut.String(), "Dev MCP:") || !strings.Contains(humanOut.String(), "http://127.0.0.1:43210/mcp") {
		t.Fatalf("expected human banner to display Dev MCP URL, got:\n%s", humanOut.String())
	}

	var jsonOut bytes.Buffer
	jsonConsole := newRunConsole(&jsonOut, &bytes.Buffer{}, false, true, "shop", "/tmp/app")
	jsonConsole.Banner(runURLs{
		API:    "http://127.0.0.1:4100",
		DevMCP: "http://127.0.0.1:43210/mcp",
	})
	var envelope struct {
		Data struct {
			Type string         `json:"type"`
			Data map[string]any `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(jsonOut.Bytes()), &envelope); err != nil {
		t.Fatalf("unmarshal run.ready event: %v", err)
	}
	if envelope.Data.Type != "run.ready" || envelope.Data.Data["dev_mcp_url"] != "http://127.0.0.1:43210/mcp" {
		t.Fatalf("expected run.ready event with dev_mcp_url, got %+v", envelope)
	}
}
