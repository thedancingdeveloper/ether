#!/usr/bin/env python3
"""Reproduce Ether's qjs.wasm from the unmodified qjs v0.0.6 binary.

Requires wabt 1.0.42's wasm2wat and wat2wasm. Usage: python3 patch-wasm.py UPSTREAM_WASM
"""
import hashlib
import pathlib
import subprocess
import sys
import tempfile

original = pathlib.Path(sys.argv[1])
assert hashlib.sha256(original.read_bytes()).hexdigest() == "88fcbeead33cca3ec8394feb0fb3eec8047ec9ac5062aba7a63799cee11989b7"
with tempfile.TemporaryDirectory() as tmp:
    wat = pathlib.Path(tmp) / "qjs.wat"
    subprocess.run(["wasm2wat", str(original), "-o", str(wat)], check=True)
    text = wat.read_text()
    # The optimizer inlines New_QJSContext into New_QJS, hence two sites.
    calls = """    call 1093
    local.get 0
    call 1095
    local.get 0
    call 1103
    local.get 0
    call 42
    local.get 0"""
    assert text.count(calls) == 2
    # Suppress the registrations (std, os, bjson) and js_set_global_objs,
    # which imports those modules and installs their globals. Keep the context.
    text = text.replace(calls, "")
    # The context was left on the stack by local.tee; avoid an extra value.
    text = text.replace("    local.tee 0\n\n)", "    local.tee 0)")
    # In this pinned build JS_ExecutePendingJob (func 279) compares the
    # queue's first link (rt+184) with its sentinel (rt+180). Export that
    # same check without executing a job. JSContext->rt is at offset 16,
    # as used by js_std_await (func 1102) before calling func 279.
    # QJS_Eval's global branch calls load_buf (func 27), then awaits the
    # result and pumps the event loop. Export just the script evaluation
    # so the host can inspect the queue before any pending jobs run.
    assert "        call 27\n        local.set 3" in text
    text = text.rstrip()[:-1] + """
  (export "QJS_EvalWithoutJobs" (func 27))
  (func $qjs_has_pending_jobs (param $ctx i32) (result i32)
    (local $rt i32)
    local.get $ctx
    i32.load offset=16
    local.tee $rt
    i32.load offset=184
    local.get $rt
    i32.const 180
    i32.add
    i32.ne)
  (export "QJS_HasPendingJobs" (func $qjs_has_pending_jobs))
)
"""
    wat.write_text(text)
    output = pathlib.Path(__file__).with_name("qjs.wasm")
    subprocess.run(["wat2wasm", str(wat), "-o", str(output)], check=True)
    assert hashlib.sha256(output.read_bytes()).hexdigest() == "a95fb1894e1dac76f459087a68c7f8ed96c94d555a1d7eb5d3f7673e719b5851"
