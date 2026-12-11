"""Another-session turn scenarios for BITS_FAKE_BACKEND=1. Start with `BITS_FAKE_BACKEND=1 go run . --permissions manual`.

Run one from the Starlark console, for example:
  load("remote.star", "stream_answer"); stream_answer()

Each schedules a turn from another session on the open conversation after this
turn ends, for following an open conversation.
"""

def _remote_reply():
    think("Checking the latest metrics from another session.")
    sleep("500ms")
    say("This turn started in another session and streamed live.")

def stream_answer(delay = "1s"):
    """Another session streams reasoning and an answer on the open conversation."""
    say("Waiting for a turn from another session.")
    remote_turn(_remote_reply, delay = delay, prompt = "Check the latest metrics")

def _remote_tool_call():
    say("Requesting a client tool from another session. ")
    call("read_file", {"path": "go.mod"})

def remote_client_call(delay = "1s"):
    """Another session emits a client tool call on the open conversation."""
    say("Waiting for a remote client tool call.")
    remote_turn(_remote_tool_call, delay = delay, prompt = "Read go.mod from another session")
