# Worker ABI v1

The host and each worker communicate over private HTTP/2 Unix sockets. Use the [bundle schema](../schemas/scenery.worker-bundle.schema.json) to inspect a launch descriptor and the [wire vectors](../../internal/contract/testdata/worker-wire-v1.json) to check an implementation against the other SDKs.

## Host to worker

The [host transport](../../sdk/rust/scenery-kernel/src/transport.rs) and [Go worker](../../runtime/worker_go.go) implement readiness, invocation and cancellation. The [host ABI types](../../sdk/rust/scenery-kernel/src/abi.rs) describe the envelope. See [SSE framing](../../sdk/rust/scenery-kernel/src/http_sse.rs) for streaming outcomes.

## Worker to Host

The [host capability dispatcher](../../sdk/rust/scenery-kernel/src/host.rs) resolves invocation scope. The [Go capability client](../../runtime/worker_go_capabilities.go) builds the corresponding requests. The [event implementation](../../sdk/rust/scenery-kernel/src/events.rs) defines receipt and deduplication behavior.

## Delivery and cancellation

Transport delivery status determines whether dispatch could already have reached the worker. Follow [transport](../../sdk/rust/scenery-kernel/src/transport.rs), [generation retirement](../../sdk/rust/scenery-kernel/src/supervisor.rs) and [durable lease handling](../../sdk/rust/scenery-kernel/src/durable_lifecycle.rs) for retry and shutdown decisions.

## Tools and assistant ingress

See [assistant ingress](../../sdk/rust/scenery-kernel/src/assistant.rs), the [private runtime descriptor](../schemas/scenery.assistant.runtime-descriptor.schema.json) and [failure replay](../../sdk/rust/scenery-kernel/src/replay.rs).
