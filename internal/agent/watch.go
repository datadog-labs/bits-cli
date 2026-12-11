package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

var errWatchStopped = errors.New("watch stopped")

type watchRefusedError struct{ error }

func (e watchRefusedError) Unwrap() error { return e.error }

type rejectedPrompt struct {
	block Block
	after BlockID
	need  int // saved copies of block text needed in a replay to retire it
}

// canWatch gates idle watching to interactive, regular, confirmed, writable, non-empty conversations.
func (e *Engine) canWatch() bool {
	return e.follower != nil && !e.runtimeStatus.MultiAgent && !e.busy && !e.loadPending && e.confirmed && !e.readOnly && !e.watchRefused && e.opts.ConversationID != "" && len(e.transcript.Blocks()) > 0 && e.life.Err() == nil
}

func (e *Engine) stopWatch() {
	if e.watchCancel != nil {
		e.watchCancel()
		e.watchCancel = nil
	}
	e.watchSeq++
}

func (e *Engine) startWatch() {
	e.stopWatch()
	if !e.canWatch() {
		return
	}
	conversation, seq := e.opts.ConversationID, e.watchSeq
	ctx, cancel := context.WithCancel(context.Background())
	e.watchCancel = cancel
	e.workers.Add(1)
	e.work(ctx, func(ctx context.Context) { e.watch(ctx, seq, e.follower, conversation) })
}

// watch subscribes while idle and folds remote turns read-only; live end/stop
// markers re-subscribe so a completed replay decides whether the turn ended.
func (e *Engine) watch(ctx context.Context, seq uint64, follower TaskBackend, conversation string) {
	refresher, ok := follower.(credentialRefresher)
	refreshes, replayed, failures := ok && refresher.RefreshesCredentials(), false, 0
	for {
		var replay []assistant.Message
		live := false
		err := follower.Subscribe(ctx, conversation, assistant.SubscribeOptions{}, func(msg assistant.Message) error {
			switch {
			case !live && msg.Content.Type == assistant.ContentReplayComplete:
				live, replayed = true, true
				if !e.applyWatchReplay(seq, replay) {
					return errWatchStopped
				}
				replay = nil
			case !live:
				replay = append(replay, msg)
			case taskIDOf(msg) != "":
			case msg.Content.Kind() == assistant.KindStop, msg.Content.TurnStatus != nil && msg.Content.TurnStatus.Status != "started":
				return errConfirm
			default:
				if !e.applyWatchMessage(seq, msg) {
					return errWatchStopped
				}
			}
			return nil
		})
		if ctx.Err() != nil || errors.Is(err, errWatchStopped) {
			return
		}
		var delay time.Duration
		switch {
		case errors.Is(err, errConfirm):
			failures = 0
			continue
		case live && err == nil:
			// Server closes idle streams; re-attach after reconnectBase.
			failures, delay = 0, reconnectBase
		default:
			if live {
				failures = 0
			}
			failures++
			var retry bool
			if delay, retry = reconnectDelay(err, failures, replayed, refreshes); !retry {
				e.do(func() { e.watchRefused = e.watchRefused || seq == e.watchSeq })
				return
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (e *Engine) applyWatchReplay(seq uint64, messages []assistant.Message) bool {
	return get(e, func() bool {
		if e.busy || seq != e.watchSeq || e.life.Err() != nil {
			return false
		}
		running, split := turnRunning(messages), forkSplit(e.forkSource, messages)
		prev, prevBlocks := e.transcript, e.transcript.Blocks()
		rebuilt := NewTranscript()
		rebuilt.userSeq = prev.userSeq
		kept, settled := map[BlockID]Block{}, map[BlockID]Block{}
		for _, b := range prevBlocks {
			if split > 0 && b.ID.Scope == ScopeCopied {
				rebuilt.push(b)
			}
			if b.Tool != nil && b.Run != 0 && b.Tool.IsClientSide && b.Tool.Status.IsTerminal() {
				kept[b.ID] = b
			}
			if b.Tool != nil && e.settled[b.ID] {
				settled[b.ID] = b
			}
		}
		var usage *assistant.Usage
		for _, msg := range messages[split:] {
			if taskIDOf(msg) == "" {
				rebuilt.AppendMessage(msg)
				if msg.Results != nil && msg.Results.Usage != nil {
					usage = msg.Results.Usage
				}
			}
		}
		if !running {
			rebuilt.FinalizeAll()
		}
		for i := range rebuilt.blocks {
			b := &rebuilt.blocks[i]
			if b.Tool == nil {
				continue
			}
			if p, ok := kept[b.ID]; ok && b.Tool.IsClientSide {
				*b = p
			} else if p, ok := settled[b.ID]; ok && !b.Tool.Status.IsTerminal() {
				*b = p
			} else if ok {
				delete(e.settled, b.ID)
			}
		}
		moved := movedBlocks(prevBlocks, rebuilt)
		e.rejected = preserveRejected(rebuilt, e.rejected, moved)
		preserveErrors(rebuilt, prevBlocks, running)
		e.continuation = nil
		if !running {
			e.continuation = continuationFromHistory(messages[split:])
		}
		if blocksEqual(rebuilt.blocks, prevBlocks) {
			if usage != nil && !reflect.DeepEqual(usage, e.usage) {
				e.usage = usage
				e.publish()
			}
			return true
		}
		rebuilt.supersede(prev)
		e.transcript = rebuilt
		if usage != nil {
			e.usage = usage
		}
		e.remapAnchors(moved)
		e.discoverTasks()
		e.publish()
		return true
	})
}

func (e *Engine) applyWatchMessage(seq uint64, msg assistant.Message) bool {
	return get(e, func() bool {
		if e.busy || seq != e.watchSeq || e.life.Err() != nil {
			return false
		}
		if (msg.Content.TurnStatus != nil && msg.Content.TurnStatus.Status == "started") || (assistant.RoleOf(msg.Role) == assistant.RoleUser && msg.Content.Kind() == assistant.KindText) {
			e.continuation = nil
		}
		_, changed := e.transcript.AppendMessage(msg)
		if msg.Results != nil && msg.Results.Usage != nil {
			e.usage, changed = msg.Results.Usage, true
		}
		if changed {
			e.discoverTasks()
			e.publish()
		}
		return true
	})
}

func isUserTextPrompt(b Block) bool {
	return b.Role == assistant.RoleUser && b.Kind == assistant.KindText && b.Markdown != nil
}

func userPromptCount(blocks []Block, text string) (n int) {
	for _, b := range blocks {
		if isUserTextPrompt(b) && b.Markdown.Content == text {
			n++
		}
	}
	return n
}

// preserveRejected keeps unsaved local prompts at their submission position and
// retires any whose text now has enough saved copies in the replay.
//
// NOTE: identical prompt text cannot be told apart, so a later same-text prompt
// from another session also satisfies the count.
func preserveRejected(rebuilt *Transcript, rejected []rejectedPrompt, moved map[BlockID]BlockID) []rejectedPrompt {
	if len(rejected) == 0 {
		return nil
	}
	saved := map[string][]BlockID{}
	for _, b := range rebuilt.blocks {
		if b.ID.Scope != ScopeLocal && isUserTextPrompt(b) {
			saved[b.Markdown.Content] = append(saved[b.Markdown.Content], b.ID)
		}
	}
	remaining := make([]rejectedPrompt, 0, len(rejected))
	for _, p := range rejected {
		if p.block.Markdown != nil {
			if ids := saved[p.block.Markdown.Content]; len(ids) >= p.need {
				moved[p.block.ID] = ids[p.need-1]
				continue
			}
		}
		remaining = append(remaining, p)
		if _, ok := rebuilt.index[p.block.ID]; ok {
			continue
		}
		after := p.after
		if _, ok := rebuilt.index[after]; !ok && moved[after] != (BlockID{}) {
			after = moved[after]
		}
		idx := len(rebuilt.blocks)
		if after == (BlockID{}) {
			idx = 0
		} else if j, ok := rebuilt.index[after]; ok {
			idx = j + 1
		}
		insertBlock(rebuilt, idx, p.block)
	}
	return remaining
}

func insertBlock(t *Transcript, idx int, b Block) {
	t.blocks = slices.Insert(t.blocks, idx, b)
	for j := idx; j < len(t.blocks); j++ {
		t.index[t.blocks[j].ID] = j
	}
}

// preserveErrors restores local error flags dropped by history and keeps a trailing error until a new turn starts.
func preserveErrors(rebuilt *Transcript, prevBlocks []Block, running bool) {
	for _, b := range prevBlocks {
		plainID := BlockID{Scope: ScopeMessage, Key: b.MessageID, Kind: assistant.KindText}
		i, ok := rebuilt.index[plainID]
		if _, has := rebuilt.index[b.ID]; !b.Error || b.MessageID == "" || b.Markdown == nil || has || !ok {
			continue
		}
		if target := &rebuilt.blocks[i]; target.Role == assistant.RoleAssistant && !target.Error && target.Markdown != nil {
			switch {
			case target.Markdown.Content == b.Markdown.Content:
				delete(rebuilt.index, plainID)
				rebuilt.blocks[i], rebuilt.index[b.ID] = b, i
				rebuilt.hasOpen = rebuilt.hasOpen && rebuilt.openStream != plainID
			case strings.HasSuffix(target.Markdown.Content, b.Markdown.Content):
				target.Markdown = &assistant.MarkdownPayload{Content: strings.TrimSuffix(target.Markdown.Content, b.Markdown.Content)}
				insertBlock(rebuilt, i+1, b)
			}
		}
	}
	if len(prevBlocks) > 0 && !running {
		last := prevBlocks[len(prevBlocks)-1]
		if _, ok := rebuilt.index[last.ID]; last.Error && !ok && userTurnCount(rebuilt.blocks) <= userTurnCount(prevBlocks) {
			rebuilt.push(last)
		}
	}
}

func userTurnCount(blocks []Block) (n int) {
	for _, b := range blocks {
		if b.Role == assistant.RoleUser && b.Kind == assistant.KindText {
			n++
		}
	}
	return n
}

func movedBlocks(prev []Block, rebuilt *Transcript) map[BlockID]BlockID {
	moved := map[BlockID]BlockID{}
	for i, b := range prev {
		if _, ok := rebuilt.index[b.ID]; !ok && len(rebuilt.blocks) > 0 {
			moved[b.ID] = rebuilt.blocks[min(i, len(rebuilt.blocks)-1)].ID
		} else if !ok {
			moved[b.ID] = BlockID{}
		}
	}
	return moved
}

func (e *Engine) remapAnchors(moved map[BlockID]BlockID) {
	remap := func(id *BlockID) {
		if _, ok := e.transcript.index[*id]; !ok {
			if after, ok := moved[*id]; ok {
				*id = after
			}
		}
	}
	for i := range e.outages {
		remap(&e.outages[i].After)
	}
	for i := range e.rejected {
		remap(&e.rejected[i].after)
	}
	for _, t := range e.tasks {
		for i := range t.Places {
			remap(&t.Places[i].After)
		}
	}
}

// blocksEqual compares two block slices ignoring Rev and Run.
func blocksEqual(a, b []Block) bool {
	return slices.EqualFunc(a, b, func(x, y Block) bool {
		x.Rev, x.Run, y.Rev, y.Run = 0, 0, 0, 0
		return reflect.DeepEqual(x, y)
	})
}
