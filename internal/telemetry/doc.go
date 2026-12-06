// Package telemetry holds Ether's OpenTelemetry setup: Init (off unless
// ETHER_OTEL=1), the Start helper that picks a span class, and WrapHandler,
// which stamps trace and span IDs onto log records.
//
// Hot-path registry. Each row names a path that is instrumented or planned:
//
//	| path          | spans                  | attributes                                    | metrics                | class                      |
//	| ------------- | ---------------------- | --------------------------------------------- | ---------------------- | -------------------------- |
//	| playback/NNTP | usenet.body (WI-5183)  | usenet.* body fields (WI-5183)                | ether.usenet.* (WI-5183) | Interactive, Background for prefetch |
//
// Rows not listed yet are the playback paths still planned under WI-5184.
package telemetry
