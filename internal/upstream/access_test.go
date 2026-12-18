package upstream

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/tinfoilsh/voice-harness/internal/voice"
)

// trader stands in for an enclave's credential service: it trades the
// caller's credential for a key and a header that name the trade.
type trader struct {
	mu     sync.Mutex
	trades int
	// answer, when set, is what every trade is answered with, and status the
	// status it is answered with when that is not 200.
	answer string
	status int
}

func (s *trader) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trades++
	switch {
	case r.Header.Get("Authorization") != testCredential:
		http.Error(w, "unknown ticket", http.StatusUnauthorized)
	case s.status != 0:
		http.Error(w, "no", s.status)
	case s.answer != "":
		fmt.Fprint(w, s.answer)
	default:
		fmt.Fprintf(w, `{"authorization":"Bearer traded-%d","headers":{"X-Usage-Context":"context-%d"},"expires_in":600}`, s.trades, s.trades)
	}
}

func (s *trader) made() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trades
}

// shown is what a stand-in for the model services was shown with each request.
type shown struct {
	mu     sync.Mutex
	seen   []string
	refuse string
}

func (s *shown) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r.URL.Path+" "+r.Header.Get("Authorization")+" "+r.Header.Get("X-Usage-Context"))
	refuse := s.refuse != "" && r.Header.Get("Authorization") == s.refuse
	s.mu.Unlock()
	switch {
	case refuse:
		http.Error(w, "expired", http.StatusUnauthorized)
	case r.URL.Path == speechPath:
		w.Header().Set("Content-Type", speechMediaType)
	case r.URL.Path == decisionPath:
		fmt.Fprint(w, `{"answers":[{"name":"first","probability":0.5}]}`)
	default:
		http.Error(w, "no such service", http.StatusBadRequest)
	}
}

func (s *shown) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// trading returns the model services as a caller of an enclave with a
// credential service uses them, and how often its credential was reported
// taken and refused.
func trading(t *testing.T, router http.Handler, service *trader) (up voice.Upstream, taken, refused *int) {
	t.Helper()
	models := httptest.NewServer(router)
	t.Cleanup(models.Close)
	beside := httptest.NewServer(service)
	t.Cleanup(beside.Close)
	taken, refused = new(int), new(int)
	up = Unverified(models.URL, models.Client()).WithAccess(beside.URL+"/credentials").
		For(func() string { return testCredential }, func() { *taken++ }, func() { *refused++ })
	return up, taken, refused
}

func speak(up voice.Upstream) error {
	return up.Speak(context.Background(), voice.SpeechRequest{Model: "qwen3-tts", Voice: "serena", Text: "Hello."}, func([]byte) {})
}

func TestModelServicesAreShownWhatTheCredentialIsTradedFor(t *testing.T) {
	router, service := &shown{}, &trader{}
	up, taken, refused := trading(t, router, service)
	if err := speak(up); err != nil {
		t.Fatal(err)
	}
	if _, err := up.Decide(context.Background(), voice.DecisionRequest{Model: "decision-medium", Input: "A line.", Questions: []voice.Question{{Name: "first", Instructions: "Is it a line?"}}}); err != nil {
		t.Fatal(err)
	}
	// The recognizer's connection is refused by this stand-in; what it was
	// shown as it dialed is what counts.
	recognizer := up.Transcribe(t.Context(), "voxtral-mini-4b-realtime", func(string) {}, func(string, string) {})
	for deadline := time.Now().Add(testWait); len(router.requests()) < 3 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	recognizer.Close()
	want := []string{speechPath + " Bearer traded-1 context-1", decisionPath + " Bearer traded-1 context-1", realtimePath + " Bearer traded-1 context-1"}
	if got := router.requests(); len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("the model services were shown %q", got)
	}
	if service.made() != 1 || *taken == 0 || *refused != 0 {
		t.Fatalf("%d trades, the credential reported taken %d times and refused %d times", service.made(), *taken, *refused)
	}

	// A trade is made again once half its life has passed.
	held := up.(*caller)
	held.trading.Lock()
	held.traded.renew = time.Now().Add(-time.Second)
	held.trading.Unlock()
	if err := speak(up); err != nil {
		t.Fatal(err)
	}
	if got := router.requests(); got[len(got)-1] != speechPath+" Bearer traded-2 context-2" {
		t.Fatalf("after its renewal the trade showed %q", got[len(got)-1])
	}
	// While the service cannot be asked, the last trade stands for the rest
	// of its life.
	service.mu.Lock()
	service.status = http.StatusServiceUnavailable
	service.mu.Unlock()
	held.trading.Lock()
	held.traded.renew = time.Now().Add(-time.Second)
	held.trading.Unlock()
	if err := speak(up); err != nil {
		t.Fatalf("with the credential service away and a trade that still stands: %v", err)
	}
	if got := router.requests(); got[len(got)-1] != speechPath+" Bearer traded-2 context-2" || *refused != 0 {
		t.Fatalf("with the credential service away the model services were shown %q", got[len(got)-1])
	}
}

func TestSessionWithNothingToAskKeepsItsTradeCurrent(t *testing.T) {
	// A trade good for a second is due again after half of one.
	router, service := &shown{}, &trader{answer: `{"authorization":"Bearer traded","expires_in":1}`}
	up, _, refused := trading(t, router, service)
	ctx, stop := context.WithCancel(t.Context())
	kept := make(chan struct{})
	go func() {
		up.Keep(ctx)
		close(kept)
	}()
	began := time.Now()
	for deadline := began.Add(testWait); service.made() < 2 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
	}
	if service.made() < 2 || len(router.requests()) != 0 || *refused != 0 {
		t.Fatalf("a session with nothing to ask made %d trades, asked the model services %q and was refused %d times", service.made(), router.requests(), *refused)
	}
	// The next trade is made while the one before still stands.
	if took := time.Since(began); took >= time.Second {
		t.Fatalf("a trade good for a second was made again after %v", took)
	}
	stop()
	select {
	case <-kept:
	case <-time.After(testWait):
		t.Fatal("a session that is over still keeps its trade")
	}

	// A credential the service refuses is kept no longer, and ends its session.
	models := httptest.NewServer(router)
	t.Cleanup(models.Close)
	beside := httptest.NewServer(&trader{})
	t.Cleanup(beside.Close)
	ended := 0
	another := Unverified(models.URL, models.Client()).WithAccess(beside.URL+"/credentials").
		For(func() string { return "Bearer another ticket" }, func() {}, func() { ended++ })
	gone := make(chan struct{})
	go func() {
		another.Keep(t.Context())
		close(gone)
	}()
	select {
	case <-gone:
	case <-time.After(testWait):
		t.Fatal("a refused credential was still traded")
	}
	if ended != 1 {
		t.Fatalf("a credential refused while nothing was asked ended its session %d times", ended)
	}
}

func TestEnclavesOwnServicesAreShownTheCallersCredential(t *testing.T) {
	router, service := &shown{}, &trader{}
	models := httptest.NewServer(router)
	t.Cleanup(models.Close)
	beside := httptest.NewServer(service)
	t.Cleanup(beside.Close)
	var asked string
	own := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Authorization") + " " + r.Header.Get("X-Usage-Context")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", sseDone)
	}))
	t.Cleanup(own.Close)
	up := Unverified(models.URL, models.Client()).WithAccess(beside.URL+"/credentials").WithResponder(own.URL+"/turns").
		For(func() string { return testCredential }, func() {}, func() {})
	if err := speak(up); err != nil {
		t.Fatal(err)
	}
	question := "Hi"
	if _, err := up.Chat(context.Background(), voice.ChatRequest{Model: "any", Messages: []voice.Message{{Role: "user", Content: &question}}}, func(voice.ChatDelta) {}); err != nil {
		t.Fatal(err)
	}
	// The reply's service is of the enclave: it gets the ticket, and nothing
	// of what the ticket was traded for.
	if asked != testCredential+" " || len(router.requests()) != 1 {
		t.Fatalf("the reply's service was shown %q, and the model services were asked %q", asked, router.requests())
	}
}

func TestRefusalOfATradeThatAgedIsNotTheCredentials(t *testing.T) {
	router, service := &shown{refuse: "Bearer traded-1"}, &trader{}
	up, _, refused := trading(t, router, service)
	// A trade the model services refuse at once is no good: the credential
	// is refused.
	if err := speak(up); err == nil || *refused != 1 {
		t.Fatalf("a trade refused as it was made: error %v, %d refusals", err, *refused)
	}

	router, service = &shown{refuse: "Bearer traded-1"}, &trader{}
	up, _, refused = trading(t, router, service)
	router.mu.Lock()
	router.refuse = ""
	router.mu.Unlock()
	if err := speak(up); err != nil {
		t.Fatal(err)
	}
	// The same trade refused a while later has only aged: it is made again.
	held := up.(*caller)
	held.trading.Lock()
	held.traded.made = time.Now().Add(-time.Minute)
	held.trading.Unlock()
	router.mu.Lock()
	router.refuse = "Bearer traded-1"
	router.mu.Unlock()
	if err := speak(up); err == nil {
		t.Fatal("a refused sentence returned no error")
	}
	if err := speak(up); err != nil || *refused != 0 || service.made() != 2 {
		t.Fatalf("after an aged trade was refused: error %v, %d refusals, %d trades", err, *refused, service.made())
	}
}

func TestTradeThatCannotBeUsedShowsTheModelServicesNothing(t *testing.T) {
	for name, answer := range map[string]string{
		"no credential":                    `{"expires_in":600}`,
		"no life":                          `{"authorization":"Bearer traded"}`,
		"a long life":                      `{"authorization":"Bearer traded","expires_in":86400}`,
		"a header HTTP gives a meaning to": `{"authorization":"Bearer traded","headers":{"Host":"elsewhere.example"},"expires_in":600}`,
		"a header value over two lines":    `{"authorization":"Bearer traded","headers":{"X-Usage-Context":"one\r\ntwo"},"expires_in":600}`,
		"not an answer":                    `traded`,
	} {
		router, service := &shown{}, &trader{answer: answer}
		up, taken, refused := trading(t, router, service)
		if err := speak(up); err == nil || len(router.requests()) != 0 || *taken != 0 || *refused != 0 {
			t.Errorf("%s: error %v, the model services were asked %q, taken %d, refused %d", name, err, router.requests(), *taken, *refused)
		}
	}
	// A service that refuses the caller's credential ends its session.
	router, service := &shown{}, &trader{}
	models := httptest.NewServer(router)
	t.Cleanup(models.Close)
	beside := httptest.NewServer(service)
	t.Cleanup(beside.Close)
	refused := 0
	up := Unverified(models.URL, models.Client()).WithAccess(beside.URL+"/credentials").
		For(func() string { return "Bearer another ticket" }, func() { t.Error("a refused credential was reported as taken") }, func() { refused++ })
	if err := speak(up); err == nil || refused != 1 || len(router.requests()) != 0 {
		t.Fatalf("a credential its service refused: error %v, %d refusals, the model services were asked %q", err, refused, router.requests())
	}
}
