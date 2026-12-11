package tui

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

type blockingEntitySearcher struct {
	started  chan assistant.SearchEntitiesInput
	canceled chan struct{}
}

func (s *blockingEntitySearcher) SearchEntities(ctx context.Context, input assistant.SearchEntitiesInput) (assistant.SearchEntitiesResponse, error) {
	s.started <- input
	<-ctx.Done()
	close(s.canceled)
	return assistant.SearchEntitiesResponse{}, ctx.Err()
}

type staticEntitySearcher struct {
	response assistant.SearchEntitiesResponse
	err      error
	inputs   []assistant.SearchEntitiesInput
}

func (s *staticEntitySearcher) SearchEntities(_ context.Context, input assistant.SearchEntitiesInput) (assistant.SearchEntitiesResponse, error) {
	s.inputs = append(s.inputs, input)
	return s.response, s.err
}

type acceptingBackend struct {
	requests chan assistant.SendOptions
}

func (b *acceptingBackend) Send(_ context.Context, _ any, opts assistant.SendOptions, _ func(assistant.AssistantResponse) error) (string, error) {
	b.requests <- opts
	return "conversation-1", nil
}

func syncAndRunEntitySearchDebounce(t *testing.T, m *Model) entitySearchDebounceMsg {
	t.Helper()
	var msg tea.Msg
	synctest.Test(t, func(t *testing.T) {
		debounce := m.syncEntitySearch()
		if debounce == nil {
			t.Fatal("query did not arm debounce")
		}
		msg = debounce()
	})
	debounceMsg, ok := msg.(entitySearchDebounceMsg)
	if !ok {
		t.Fatalf("debounce message = %#v", msg)
	}
	return debounceMsg
}

func TestEntitySearchDebouncesThenCancelsSupersededRequest(t *testing.T) {
	searcher := &blockingEntitySearcher{started: make(chan assistant.SearchEntitiesInput, 1), canceled: make(chan struct{})}
	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@checkout api"})
	message := syncAndRunEntitySearchDebounce(t, m)
	if message.query != "checkout api" {
		t.Fatalf("debounce message = %#v", message)
	}
	request := m.beginEntitySearch(message)
	result := make(chan tea.Msg, 1)
	go func() { result <- request() }()
	select {
	case input := <-searcher.started:
		if input.RawQuery != "checkout api" {
			t.Fatalf("raw query = %q", input.RawQuery)
		}
	case <-time.After(time.Second):
		t.Fatal("search did not start")
	}

	m.editor.Reset()
	m.editor.Update(tea.PasteMsg{Content: "@payments"})
	if next := m.syncEntitySearch(); next == nil {
		t.Fatal("new query did not arm another debounce")
	}
	select {
	case <-searcher.canceled:
	case <-time.After(time.Second):
		t.Fatal("superseded request was not canceled")
	}
	<-result
}

func TestEntitySearchTypePrefixNarrowsRequest(t *testing.T) {
	searcher := &staticEntitySearcher{}
	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: `@service:"Assistant API"`})
	message := syncAndRunEntitySearchDebounce(t, m)
	_ = m.beginEntitySearch(message)()

	if len(searcher.inputs) != 1 {
		t.Fatalf("search requests = %d, want 1", len(searcher.inputs))
	}
	input := searcher.inputs[0]
	if input.RawQuery != "Assistant API" {
		t.Fatalf("raw query = %q, want %q", input.RawQuery, "Assistant API")
	}
	if !reflect.DeepEqual(input.SuggestionGroups, []string{"service"}) {
		t.Fatalf("suggestion groups = %#v, want service only", input.SuggestionGroups)
	}
}

func TestQuotedEditorQueryReachesSearchIntact(t *testing.T) {
	searcher := &staticEntitySearcher{}
	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: `@service:"API \"東京\" @prod"`})
	_ = m.beginEntitySearch(syncAndRunEntitySearchDebounce(t, m))()
	if len(searcher.inputs) != 1 {
		t.Fatalf("search requests = %d, want 1", len(searcher.inputs))
	}
	input := searcher.inputs[0]
	if input.RawQuery != `API "東京" @prod` || !reflect.DeepEqual(input.SuggestionGroups, []string{"service"}) {
		t.Fatalf("quoted editor query = %#v", input)
	}
}

func TestEntitySearchBlockedByLogoutState(t *testing.T) {
	for _, state := range []string{"pending", "running", "completed"} {
		t.Run(state, func(t *testing.T) {
			searcher := &staticEntitySearcher{}
			m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher})
			m.editor.Focus()
			m.editor.Update(tea.PasteMsg{Content: "@check"})
			_ = m.syncEntitySearch()
			message := entitySearchDebounceMsg{generation: m.entitySearchTask.gen, query: "check"}
			if state == "pending" {
				m.op.then = thenLogout
			}
			if state == "running" {
				m.op.kind = opLogout
			}
			m.loggedOut = state == "completed"
			if cmd := m.beginEntitySearch(message); cmd != nil {
				t.Fatal("logout allowed queued search to start")
			}
			m.applyEntitySearchResult(entitySearchResultMsg{generation: message.generation, query: message.query})
			if m.entitySearchCache.len() != 0 {
				t.Fatal("logout accepted search results")
			}
			if cmd := m.syncEntitySearch(); cmd != nil || m.entitySearchActive {
				t.Fatal("logout scheduled a search")
			}
		})
	}
}

func TestLogoutCancelsEntitySearch(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "immediate", true: "pending turn drain"}[pending], func(t *testing.T) {
			searcher := &blockingEntitySearcher{started: make(chan assistant.SearchEntitiesInput, 1), canceled: make(chan struct{})}
			m := New(Config{
				Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher,
				Logout: func(context.Context) (bool, error, error) { return true, nil, nil },
			})
			t.Cleanup(m.stopEntitySearch)
			m.editor.Focus()
			m.editor.Update(tea.PasteMsg{Content: "@check"})
			_ = m.syncEntitySearch()
			message := entitySearchDebounceMsg{generation: m.entitySearchTask.gen, query: "check"}
			request := m.beginEntitySearch(message)
			result := make(chan tea.Msg, 1)
			go func() { result <- request() }()
			select {
			case <-searcher.started:
			case <-time.After(time.Second):
				t.Fatal("search did not start")
			}
			if pending {
				m.requestLogout()
			} else {
				m.startLogout()
				t.Cleanup(m.op.cancel)
			}
			select {
			case <-searcher.canceled:
			case <-time.After(time.Second):
				t.Fatal("logout did not cancel search")
			}
			m.applyEntitySearchResult((<-result).(entitySearchResultMsg))
			if m.entitySearchActive || m.editor.MenuOpen() || m.entitySearchCache.len() != 0 {
				t.Fatal("search state survived logout transition")
			}
			if cmd := m.beginEntitySearch(message); cmd != nil {
				t.Fatal("logout did not invalidate debounce")
			}
			m.editor.Update(tea.PasteMsg{Content: "out"})
			if cmd := m.syncEntitySearch(); cmd != nil {
				t.Fatal("typing during logout started a search")
			}
		})
	}
}

func TestLogoutInvalidatesQueuedSearchAndFailureAllowsRetry(t *testing.T) {
	searcher := &staticEntitySearcher{}
	logoutErr := errors.New("credential store unavailable")
	m := New(Config{
		Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{}), Entities: searcher,
		Logout: func(context.Context) (bool, error, error) { return true, nil, logoutErr },
	})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	_ = m.syncEntitySearch()
	message := entitySearchDebounceMsg{generation: m.entitySearchTask.gen, query: "check"}
	queued := m.beginEntitySearch(message)
	logout := m.startLogout()
	result := queued().(entitySearchResultMsg)
	if !errors.Is(result.err, context.Canceled) || len(searcher.inputs) != 0 {
		t.Fatal("queued command called searcher after logout started")
	}
	m.applyLogoutResult(logout().(logoutResultMsg))
	if m.beginEntitySearch(message) != nil {
		t.Fatal("failed logout revived a stale debounce")
	}
	m.applyEntitySearchResult(m.beginEntitySearch(syncAndRunEntitySearchDebounce(t, m))().(entitySearchResultMsg))
	if len(searcher.inputs) != 1 {
		t.Fatal("retried search did not reach backend")
	}
	logoutErr = nil
	logout = m.startLogout()
	m.applyLogoutResult(logout().(logoutResultMsg))
	if m.entitySearcher != nil || m.entitySearchTask.running() || m.syncEntitySearch() != nil {
		t.Fatal("successful logout retained authenticated search")
	}
}

func TestEntitySearchQuerySyntaxDistinguishesTypedAndLiteralSearch(t *testing.T) {
	tests := []struct {
		query  string
		raw    string
		groups []string
	}{
		{query: "service:assistant", raw: "assistant", groups: []string{"service"}},
		{query: `service:"Assistant API"`, raw: "Assistant API", groups: []string{"service"}},
		{query: "service: Assistant API", raw: "service: Assistant API", groups: assistant.DefaultEntitySuggestionGroups},
		{query: `"service: Assistant API"`, raw: "service: Assistant API", groups: assistant.DefaultEntitySuggestionGroups},
		{query: "unknown:assistant", raw: "unknown:assistant", groups: assistant.DefaultEntitySuggestionGroups},
	}
	for _, test := range tests {
		t.Run(test.query, func(t *testing.T) {
			raw, groups := parseEntitySearchQuery(test.query)
			if raw != test.raw || !reflect.DeepEqual(groups, test.groups) {
				t.Fatalf("parseEntitySearchQuery(%q) = (%q, %#v), want (%q, %#v)", test.query, raw, groups, test.raw, test.groups)
			}
		})
	}
}

func TestQuotedEntityQueryAcceptsIncompleteAndLiteralEscapes(t *testing.T) {
	for _, test := range []struct{ query, want string }{
		{`"A \"quoted\" widget"`, `A "quoted" widget`},
		{`"A \"quoted\"`, `A "quoted"`}, // escaped final quote is not a closing delimiter
		{`"path\\`, `path\`},
		{`"path\`, `path\`},      // incomplete escape
		{`"path\to"`, `path\to`}, // unknown escapes remain literal
		{`service:path\to`, `path\to`},
		{`service:name"`, `name"`}, // an unquoted trailing quote is literal
	} {
		t.Run(test.query, func(t *testing.T) {
			raw, _ := parseEntitySearchQuery(test.query)
			if raw != test.want {
				t.Fatalf("parseEntitySearchQuery(%q) = %q, want %q", test.query, raw, test.want)
			}
		})
	}
}

func TestEntitySearchRejectsStaleResponse(t *testing.T) {
	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{})})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@new"})
	_ = m.syncEntitySearch()
	currentGeneration := m.entitySearchTask.gen
	m.applyEntitySearchResult(entitySearchResultMsg{
		generation: currentGeneration - 1,
		query:      "old",
		response: assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
			CandidateID: "old", EntityID: "old", EntityType: "service", Name: "stale-service",
		}}},
	})
	if strings.Contains(m.editor.MenuView(), "stale-service") {
		t.Fatal("stale response replaced the current menu")
	}
}

func TestEntitySearchUsesFreshBoundedCache(t *testing.T) {
	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{})})
	m.editor.Focus()
	response := assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
		CandidateID: "cached", EntityID: "checkout", EntityType: "service", Name: "checkout",
	}}}
	m.entitySearchCache.put("check", response, time.Now())
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	if command := m.syncEntitySearch(); command != nil {
		t.Fatal("fresh cache entry unexpectedly armed a request")
	}
	if !strings.Contains(ansi.Strip(m.editor.MenuView()), "checkout") {
		t.Fatalf("cached menu = %q", m.editor.MenuView())
	}
	for i := range entitySearchCacheMax + 5 {
		m.entitySearchCache.put(string(rune('a'+i)), response, time.Now())
	}
	if m.entitySearchCache.len() > entitySearchCacheMax {
		t.Fatalf("cache size = %d", m.entitySearchCache.len())
	}
}

func TestSearchFailureLeavesSubmissionUsable(t *testing.T) {
	backend := &acceptingBackend{requests: make(chan assistant.SendOptions, 1)}
	searcher := &staticEntitySearcher{err: errors.New("search unavailable")}
	m := New(Config{Engine: agent.New(backend, agent.Config{}), Entities: searcher})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@missing entity"})
	debounceMessage := syncAndRunEntitySearchDebounce(t, m)
	result := m.beginEntitySearch(debounceMessage)().(entitySearchResultMsg)
	m.applyEntitySearchResult(result)
	if !strings.Contains(m.editor.MenuView(), "Entity search unavailable") {
		t.Fatalf("error menu = %q", m.editor.MenuView())
	}

	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case <-backend.requests:
	case <-time.After(time.Second):
		t.Fatal("Enter from an error-only menu did not submit the prompt")
	}
}

func TestSelectedEntityContextIsSentOnceAndClearedAfterSubmit(t *testing.T) {
	backend := &acceptingBackend{requests: make(chan assistant.SendOptions, 2)}
	m := New(Config{Engine: agent.New(backend, agent.Config{})})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	_ = m.syncEntitySearch()
	m.applyEntitySearchResult(entitySearchResultMsg{
		generation: m.entitySearchTask.gen,
		query:      "check",
		response: assistant.SearchEntitiesResponse{
			SearchFlowID: "flow-1",
			Entities: []assistant.SearchEntity{{
				CandidateID: "candidate-1", EntityID: "checkout-api",
				EntityType: "service", Name: "checkout-api",
				URL: "https://app.datadoghq.com/services/checkout-api",
			}},
		},
	})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(m.editor.Attachments()) != 1 {
		t.Fatalf("selection did not attach entity: %#v", m.editor.Attachments())
	}
	m.editor.Update(tea.PasteMsg{Content: " inspect this"})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	first := <-backend.requests
	if first.Context == nil || len(first.Context.Entities) != 1 {
		t.Fatalf("first request context = %#v", first.Context)
	}
	entity := first.Context.Entities[0]
	if entity.Type != "service" || entity.ID != "checkout-api" || entity.Label != "checkout-api" || entity.URL != "https://app.datadoghq.com/services/checkout-api" {
		t.Fatalf("first request entity = %#v", entity)
	}
	if len(m.editor.Attachments()) != 0 {
		t.Fatalf("attachments survived submit: %#v", m.editor.Attachments())
	}
	for range agent.Follow(m.events, m.op.run) {
	}
	_ = m.endOperation()

	m.editor.Update(tea.PasteMsg{Content: "next independent turn"})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	second := <-backend.requests
	if second.Context != nil {
		t.Fatalf("next turn reused context: %#v", second.Context)
	}
}

func TestEditingMentionTextKeepsTheChipAndSendsIt(t *testing.T) {
	backend := &acceptingBackend{requests: make(chan assistant.SendOptions, 1)}
	m := New(Config{Engine: agent.New(backend, agent.Config{})})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	_ = m.syncEntitySearch()
	m.applyEntitySearchResult(entitySearchResultMsg{
		generation: m.entitySearchTask.gen,
		query:      "check",
		response: assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
			CandidateID: "candidate-1", EntityID: "dashboard-1",
			EntityType: "dashboard", Title: "Test Dashboard",
		}}},
	})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := m.editor.Value(); got != "@Test Dashboard " {
		t.Fatalf("selected mention = %q", got)
	}

	m.editor.Update(tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	m.editor.Update(tea.PasteMsg{Content: "what changed?"})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	request := <-backend.requests
	if request.Context == nil || len(request.Context.Entities) != 1 || request.Context.Entities[0].ID != "dashboard-1" {
		t.Fatalf("request context = %#v, want the chip's dashboard", request.Context)
	}
}

func TestUpRestoresThePreviousPromptWithItsChips(t *testing.T) {
	backend := &acceptingBackend{requests: make(chan assistant.SendOptions, 2)}
	m := New(Config{Engine: agent.New(backend, agent.Config{})})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	_ = m.syncEntitySearch()
	m.applyEntitySearchResult(entitySearchResultMsg{
		generation: m.entitySearchTask.gen,
		query:      "check",
		response: assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
			CandidateID: "candidate-1", EntityID: "checkout-api",
			EntityType: "service", Name: "checkout-api",
			URL: "https://app.datadoghq.com/services/checkout-api",
		}}},
	})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.editor.Update(tea.PasteMsg{Content: "inspect"})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	first := <-backend.requests
	for event := range agent.Follow(m.events, m.op.run) {
		m.applyEvent(event)
	}
	_ = m.endOperation()
	exported, _ := conversationMarkdown(m.state.Blocks, "", "")
	if !strings.HasPrefix(exported, "**You:** @checkout-api inspect\n_Related: [checkout-api](https://app.datadoghq.com/services/checkout-api)_") {
		t.Fatalf("export = %q, want the chip's Related link", exported)
	}

	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyUp})
	if got := m.editor.Attachments(); len(got) != 1 || got[0].ID != "checkout-api" || got[0].URL != "https://app.datadoghq.com/services/checkout-api" {
		t.Fatalf("recalled chips = %#v", got)
	}
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	second := <-backend.requests
	if !reflect.DeepEqual(second.Context, first.Context) {
		t.Fatalf("recalled prompt sent %#v, want %#v", second.Context, first.Context)
	}
}

func TestEntityCandidateInsertsPlainLabel(t *testing.T) {
	response := assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
		CandidateID: "candidate-1", EntityID: "dashboard-1", EntityType: "dashboard",
		Title: "Test Dashboard", AuthorName: "Test User",
	}}}
	candidates := entityCandidates(response)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %#v", candidates)
	}
	if c := candidates[0]; c.Label != "Test Dashboard" || c.Detail != "Test User" || c.Type != "dashboard" {
		t.Fatalf("row = %q %q %q, want the name, its author, and its type", c.Label, c.Detail, c.Type)
	}
	if got, want := candidates[0].Insert, "@Test Dashboard"; got != want {
		t.Fatalf("insert = %q, want %q", got, want)
	}
}

func TestUnknownEntityTypeIsNamedForDisplay(t *testing.T) {
	response := assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
		CandidateID: "candidate-1", EntityID: "custom-1", EntityType: "custom_widget",
		Name: `A "quoted" widget`,
	}}}
	candidate := entityCandidates(response)[0]
	if got, want := candidate.Label+"|"+candidate.Type, `A "quoted" widget|custom widget`; got != want {
		t.Fatalf("label = %q, want %q", got, want)
	}
	if got, want := candidate.Insert, `@A "quoted" widget`; got != want {
		t.Fatalf("insert = %q, want %q", got, want)
	}
}

func TestEntityCandidateSanitizesTerminalControls(t *testing.T) {
	unsafeLabel := "dashboard\x1b]52;c;Y2xpcGJvYXJk\a\nforged row"
	unsafeType := assistant.EntityType("dashboard\x1b[31m")
	candidates := entityCandidates(assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{
		{CandidateID: "candidate-1", EntityID: "dashboard-1", EntityType: unsafeType, Title: unsafeLabel},
		// A service reads by its tag, whose value is its id.
		{CandidateID: "candidate-2", EntityID: "x\x1b]52;c;Y2xpcA==\a", EntityType: "service"},
	}})
	candidate := candidates[0]
	for _, c := range candidates {
		for field, value := range map[string]string{"label": c.Label, "detail": c.Detail, "type": c.Type, "insert": c.Insert} {
			if strings.ContainsAny(value, "\x1b\a\n\r") {
				t.Fatalf("%s of %s retained terminal controls: %q", field, c.ID, value)
			}
		}
	}
	if candidate.Attachment == nil || candidate.Attachment.ID != "dashboard-1" || candidate.Attachment.Type != string(unsafeType) {
		t.Fatalf("sanitization changed canonical identity: %#v", candidate.Attachment)
	}

	m := New(Config{Engine: agent.New(&acceptingBackend{requests: make(chan assistant.SendOptions, 1)}, agent.Config{})})
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@dash"})
	m.editor.SetEntityResults("dash", editor.RemoteReady, []editor.Candidate{candidate})
	menu := m.editor.MenuView()
	if strings.Contains(menu, "\x1b]52;") || strings.Contains(ansi.Strip(menu), "\nforged row") {
		t.Fatalf("menu rendered untrusted control sequence: %q", menu)
	}
}

func TestClickingAComposerChipRemovesIt(t *testing.T) {
	m := newBareModel(t)
	m.mode = ModeChat
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.editor.Focus()
	m.Update(tea.PasteMsg{Content: "@check"})
	m.editor.SetEntityResults("check", editor.RemoteReady, entityCandidates(assistant.SearchEntitiesResponse{
		Entities: []assistant.SearchEntity{{
			CandidateID: "candidate-1", EntityID: "checkout-api",
			EntityType: "service", Name: "checkout-api",
		}},
	}))
	m.Update(tea.KeyPressMsg{Code: tea.KeyTab})

	x, y := -1, -1
	for row, line := range strings.Split(ansi.Strip(m.chatView()), "\n") {
		if i := strings.Index(line, "checkout-api service ×"); i >= 0 {
			x, y = ansi.StringWidth(line[:i]), row
		}
	}
	if y < 0 {
		t.Fatalf("composer shows no chip: %q", ansi.Strip(m.chatView()))
	}
	m.Update(tea.MouseMotionMsg{X: x, Y: y})
	if !m.pointerIsHand {
		t.Fatal("pointer is not a hand over the chip")
	}
	m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: x, Y: y})
	m.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: x, Y: y})
	if len(m.editor.Attachments()) != 0 || m.selection.active() {
		t.Fatalf("attachments = %#v, selection active = %v", m.editor.Attachments(), m.selection.active())
	}
	if got := m.editor.Value(); got != "@checkout-api " {
		t.Fatalf("removing the chip changed the prompt: %q", got)
	}
}
