// Code generated for the application. DO NOT EDIT.
import { freezeMetadata } from "./runtime.js";
export const clientMetadata = /* @__PURE__ */ freezeMetadata({
  "bindings": [
    "house/binding/list_scene_events_http",
    "house/binding/process_scene_http"
  ],
  "compatibilityCatalog": "compatibility-core",
  "contractRevision": "sha256:ee1906f35e232bf337291d3810646a20887b05c577006acebf87a5ba330d65f8",
  "gateways": [
    "http_gateway.public_api"
  ],
  "generator": "generate.typescript",
  "guaranteeClassifications": {
    "house/binding/list_scene_events_http": "framework_enforced",
    "house/binding/process_scene_http": "framework_enforced"
  },
  "operationMethods": {
    "house/operation/list_scene_events": [
      "listSceneEvents"
    ],
    "house/operation/process_scene": [
      "processScene"
    ]
  },
  "resources": [
    "house/operation/list_scene_events",
    "house/operation/process_scene",
    "house/record/process_scene_input",
    "house/record/process_scene_result",
    "house/record/scene_event",
    "house/record/scene_events_input",
    "house/record/scene_events_result"
  ],
  "target": "app/typescript_client/public_api",
  "typescriptClientRevision": "sha256:16dc40c9ec5f63fd11e502425a2382598501f7f8ae56e08153b62e4068711ae4"
} as const);
