"""Dropped connection scenarios for fake backend and engine reconnect tests.

Each breaks the response stream mid-turn while the turn runs on, as when the
network drops, so an engine configured to reconnect can follow the
conversation and receive the rest.
"""

def drop_mid_answer():
    """A short drop: the answer continues with nothing lost or repeated."""
    say("First part of the answer. ")
    drop()
    say("Second part, after the drop.")

def long_outage():
    """A 12s outage while the turn continues running on the backend."""
    say("Before the outage. ")
    drop(outage = "12s")
    say("Written while you were offline. ")
    sleep("3s")
    say("Done.")

def drop_at_tool_pause():
    """A drop before a client call: the call is offered, never run by itself."""
    say("Reading go.mod. ")
    drop()
    r = call("read_file", {"path": "go.mod"})
    say(r.output.splitlines()[0])
