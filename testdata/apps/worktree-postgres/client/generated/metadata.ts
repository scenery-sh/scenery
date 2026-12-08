// Code generated for the application. DO NOT EDIT.
import { freezeMetadata } from "./runtime.js";
export const clientMetadata = /* @__PURE__ */ freezeMetadata({
  "bindings": [
    "library/binding/borrow_http",
    "library/binding/create_http",
    "library/binding/list_http",
    "library/binding/return_http"
  ],
  "compatibilityCatalog": "compatibility-core",
  "contractRevision": "sha256:357e8bcfe7eb9bc02648cd77bf05ef1dca5e4540905a24755ecb0088d6080848",
  "gateways": [
    "http_gateway.public_api"
  ],
  "generator": "generate.typescript",
  "guaranteeClassifications": {
    "library/binding/borrow_http": "framework_enforced",
    "library/binding/create_http": "framework_enforced",
    "library/binding/list_http": "framework_enforced",
    "library/binding/return_http": "framework_enforced"
  },
  "operationMethods": {
    "library/operation/borrow": [
      "borrow"
    ],
    "library/operation/create": [
      "create"
    ],
    "library/operation/list": [
      "list"
    ],
    "library/operation/return": [
      "return"
    ]
  },
  "resources": [
    "library/operation/borrow",
    "library/operation/create",
    "library/operation/list",
    "library/operation/return",
    "library/record/book",
    "library/record/book_list",
    "library/record/borrow_input",
    "library/record/create_input",
    "library/record/loan",
    "library/record/lookup"
  ],
  "target": "app/typescript_client/public_api",
  "typescriptClientRevision": "sha256:39488ecd9c46128fab719a61cf495a28349c453f636beb309b5f1f79971a3fd3"
} as const);
