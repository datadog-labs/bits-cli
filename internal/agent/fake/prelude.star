# Loaded before every script. Only kitchen() names tools; it is exercised by
# the fake's engine tests against the real tools, so schema drift fails there.

true, false, null = True, False, None

def kitchen():
    """Every output type once. Read-only: never writes the workspace."""
    think("Planning a tour of every output type.")
    say("# Kitchen sink\n\nSome **bold**, `code`, and a [link](https://docs.datadoghq.com).\n\n" +
        "Entity tags: `service:checkout-api` in `env:prod`, owned by `team:checkout`, on `host:i-0a4f`; " +
        "`service:billing` is not in the catalog.\n\n" +
        "Entity links: the [p95 latency monitor](/monitors/12345?from_ts=1) is alerting " +
        "during [incident 42](/incidents/42).\n")
    tool("search_logs", {"query": "status:error"}, out="12 results")
    tool("search_logs", {"query": "status:warn"}, out="index unavailable", err=True)
    tool("search", {"q": "p95"}, out="3 monitors", ns="datadog", title="Datadog search", detail="**3** monitors match")
    tool("Skill", {"skill_name": "triage"}, out="loaded")
    tool([("get_metrics", {"query": "avg:trace.http.request.duration{*}"}, "ok"), ("list_monitors", {}, "2 monitors")])
    call([("list_files", {"path": "."}), ("read_file", {"path": "go.mod"}), ("grep_files", {"pattern": "TODO"})])
    call("exec_command", {"cmd": "echo hello"})
    call("approval_request", {"tool_name": "create_monitor", "tool_args": {"name": "p95"}, "approval_message": "Create monitor p95?"})
    call([("does_not_exist", {}), ("read_file", "{not json")])
    raw({"type": "mcp_app", "tool_call_id": "app-1", "tool_name": "show_ui", "tool_input": {}, "resource_uri": "ui://apps/dataviz", "tool_result": {"structuredContent": {"source_tool": "get_widget", "widget_definition": {"type": "timeseries", "title": "CPU usage", "requests": [{"q": "avg:system.cpu.user{*}"}]}}}})
    raw({"type": "dashboard", "title": "Checkout", "widgets": []})
    raw({"type": "background_task_update", "content": "Investigation 50% done", "event_type": "progress", "task_id": "task-1"})
    raw({"type": "memory_context", "memories": [{"memory_id": "memory-1", "title": "Checkout runbook", "preview": "Use the primary database pool."}]})
    raw({"type": "thinking", "content": "", "redacted": True})
    raw({"type": "future_content_type"})
    say("## Summary\n\n| service | p95 |\n| --- | --- |\n| `service:checkout-api` | 42ms |\n\n```go\nfmt.Println(\"done\")\n```\n")
