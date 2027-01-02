package webhook

import (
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

func push(t *testing.T, address, secret, image string) {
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

func TestNewInvalidURL(t *testing.T) {
	for _, address := range []string{"", "example.com/hook", "ftp://example.com", "http://", "://"} {
		if _, err := New(address, ""); err == nil {
			t.Errorf("no error for URL %q", address)
		}
	}
}
