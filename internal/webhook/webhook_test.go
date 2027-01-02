package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
)

type request struct {
	header http.Header
	event  event
}

// receiver answers with the given statuses in turn, and then with 200.
func receiver(t *testing.T, statuses ...int) (string, chan request) {
	t.Helper()
	got := make(chan request, 10)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e event
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Errorf("decode event: %v", err)
		}
		status := http.StatusOK
		if len(statuses) > 0 {
			status, statuses = statuses[0], statuses[1:]
		}
		w.WriteHeader(status)
		got <- request{r.Header, e}
	}))
	t.Cleanup(s.Close)
	return s.URL, got
}

func push(t *testing.T, address, secret, image string) *Webhook {
	t.Helper()
	w, err := New(address, secret)
	if err != nil {
		t.Fatal(err)
	}
	w.retryDelay = time.Millisecond
	named, err := reference.ParseNormalizedNamed(image)
	if err != nil {
		t.Fatal(err)
	}
	w.Pushed(named.(reference.NamedTagged), digest.FromString("manifest"))
	return w
}

func next(t *testing.T, got chan request) request {
	t.Helper()
	select {
	case r := <-got:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no webhook received")
		return request{}
	}
}

func TestPushed(t *testing.T) {
	for _, tc := range []struct {
		image   string
		subject string
		data    eventData
	}{
		{"registry.example.com/team/app:1.2.3", "team/app:1.2.3", eventData{Registry: "registry.example.com", Repository: "team/app", Tag: "1.2.3"}},
		{"app:latest", "library/app:latest", eventData{Registry: "docker.io", Repository: "library/app", Tag: "latest"}},
	} {
		address, got := receiver(t)
		push(t, address, "s3cret", tc.image)
		r := next(t, got)

		tc.data.Digest = digest.FromString("manifest").String()
		if r.event.Data != tc.data {
			t.Errorf("%s: got data %+v, want %+v", tc.image, r.event.Data, tc.data)
		}
		if r.event.Subject != tc.subject || r.event.Source != "https://"+tc.data.Registry {
			t.Errorf("%s: got subject %q and source %q", tc.image, r.event.Subject, r.event.Source)
		}
		if r.event.SpecVersion != "1.0" || r.event.Type != eventType || r.event.ID == "" || r.event.Time.IsZero() {
			t.Errorf("%s: incomplete event %+v", tc.image, r.event)
		}
		if ct := r.header.Get("Content-Type"); ct != "application/cloudevents+json" {
			t.Errorf("%s: got content type %q", tc.image, ct)
		}
		if secret := r.header.Get("X-Webhook-Secret"); secret != "s3cret" {
			t.Errorf("%s: got secret %q", tc.image, secret)
		}
	}
}

func TestPushedWithoutSecret(t *testing.T) {
	address, got := receiver(t)
	push(t, address, "", "app:latest")
	if _, ok := next(t, got).header["X-Webhook-Secret"]; ok {
		t.Error("secret header sent without a secret")
	}
}

func TestPushedRetries(t *testing.T) {
	address, got := receiver(t, http.StatusBadGateway, http.StatusTooManyRequests)
	push(t, address, "", "app:latest")
	first := next(t, got)
	next(t, got)
	if third := next(t, got); third.event.ID != first.event.ID {
		t.Error("a retry should repeat the same event")
	}
}

func TestPushedGivesUp(t *testing.T) {
	address, got := receiver(t, http.StatusUnauthorized)
	push(t, address, "", "app:latest")
	next(t, got)
	select {
	case <-got:
		t.Error("tried again after being refused")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPushedIgnoresRedirects(t *testing.T) {
	other, leaked := receiver(t)
	asked := make(chan struct{}, 10)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other, http.StatusTemporaryRedirect)
		asked <- struct{}{}
	}))
	defer s.Close()

	w := push(t, s.URL, "s3cret", "app:latest")
	if err := w.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || len(leaked) != 0 {
		t.Errorf("got %d requests and %d followed redirects, want 1 and 0", len(asked), len(leaked))
	}
}

func TestQueue(t *testing.T) {
	release := make(chan struct{})
	got := make(chan struct{}, 2*queueSize)
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
		got <- struct{}{}
	}))
	defer s.Close()

	w := push(t, s.URL, "", "app:latest")
	ref, _ := reference.ParseNormalizedNamed("app:latest")
	// The first message is being sent or still queued, so at most one more than the queue holds gets through.
	for range queueSize + 10 {
		w.Pushed(ref.(reference.NamedTagged), digest.FromString("manifest"))
	}

	done := make(chan error, 1)
	go func() { done <- w.Shutdown(context.Background()) }()
	select {
	case <-done:
		t.Error("shutdown didn't wait for the queued messages")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := len(got); n < queueSize || n > queueSize+1 {
		t.Errorf("got %d messages, want the %d that fit in the queue", n, queueSize)
	}
}

func TestShutdownStops(t *testing.T) {
	w, err := New("http://example.com", "")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := w.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-w.stop:
	default:
		t.Error("the sender wasn't told to stop")
	}
}

func TestShutdownDeadline(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer s.Close()
	defer close(release)

	w := push(t, s.URL, "", "app:latest")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := w.Shutdown(ctx); err == nil {
		t.Error("shutdown reported success with a message still unsent")
	}
}

func TestNewInvalidURL(t *testing.T) {
	for _, address := range []string{"", "example.com/hook", "ftp://example.com", "http://", "://"} {
		if _, err := New(address, ""); err == nil {
			t.Errorf("no error for URL %q", address)
		}
	}
}
