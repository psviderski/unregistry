// Package webhook tells another service about pushed images.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/distribution/reference"
	"github.com/google/uuid"
	"github.com/opencontainers/go-digest"
	"github.com/sirupsen/logrus"
)

const (
	eventType = "container.image.push"
	attempts  = 5
	timeout   = 10 * time.Second
	queueSize = 100
)

// Webhook sends a CloudEvents message in the structured JSON format for every pushed tag.
// See https://github.com/cloudevents/spec/blob/v1.0.2/cloudevents/formats/json-format.md
type Webhook struct {
	url    string
	secret string
	client *http.Client
	// retryDelay is the pause after the first failed attempt. It doubles after each one that follows.
	retryDelay time.Duration
	queue      chan delivery
	// pending counts the messages that are queued or being sent.
	pending  sync.WaitGroup
	stop     chan struct{}
	stopOnce sync.Once
}

type delivery struct {
	image string
	event event
}

type event struct {
	SpecVersion     string    `json:"specversion"`
	ID              string    `json:"id"`
	Type            string    `json:"type"`
	Source          string    `json:"source"`
	Subject         string    `json:"subject"`
	Time            time.Time `json:"time"`
	DataContentType string    `json:"datacontenttype"`
	Data            eventData `json:"data"`
}

type eventData struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Digest     string `json:"digest"`
}

// New creates a webhook that posts to the URL. If the secret isn't empty, it's sent in the X-Webhook-Secret header.
func New(address, secret string) (*Webhook, error) {
	u, err := url.Parse(address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// The address is left out of the error as it may contain credentials.
		return nil, errors.New("webhook URL must be a valid http or https URL")
	}
	w := &Webhook{
		url:    address,
		secret: secret,
		client: &http.Client{
			Timeout: timeout,
			// The secret is only for the configured address, and a redirect would take it elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		retryDelay: time.Second,
		queue:      make(chan delivery, queueSize),
		stop:       make(chan struct{}),
	}
	go w.run()
	return w, nil
}

// Pushed queues the message about a pushed tag, so the push neither waits for it nor fails with it. If the receiver is so
// far behind that the queue is full, the message is dropped.
func (w *Webhook) Pushed(ref reference.NamedTagged, dgst digest.Digest) {
	registry, repo := reference.Domain(ref), reference.Path(ref)
	e := event{
		SpecVersion:     "1.0",
		ID:              uuid.NewString(),
		Type:            eventType,
		Source:          "https://" + registry,
		Subject:         repo + ":" + ref.Tag(),
		Time:            time.Now().UTC(),
		DataContentType: "application/json",
		Data: eventData{
			Registry:   registry,
			Repository: repo,
			Tag:        ref.Tag(),
			Digest:     dgst.String(),
		},
	}

	w.pending.Add(1)
	select {
	case w.queue <- delivery{image: ref.String(), event: e}:
	default:
		w.pending.Done()
		logrus.WithField("image", ref.String()).Error("Dropped webhook about pushed image as too many are waiting.")
	}
}

// Shutdown waits until the queued messages are sent or the context is done, and then stops sending.
func (w *Webhook) Shutdown(ctx context.Context) error {
	defer w.stopOnce.Do(func() { close(w.stop) })

	sent := make(chan struct{})
	go func() {
		w.pending.Wait()
		close(sent)
	}()
	select {
	case <-sent:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("send queued webhooks: %w", ctx.Err())
	}
}

// run sends the queued messages one by one until the webhook is shut down.
func (w *Webhook) run() {
	for {
		var d delivery
		select {
		case d = <-w.queue:
		case <-w.stop:
			return
		}

		log := logrus.WithField("image", d.image)
		if err := w.send(d.event); err != nil {
			log.WithError(err).Error("Failed to send webhook about pushed image.")
		} else {
			log.Debug("Sent webhook about pushed image.")
		}
		w.pending.Done()
	}
}

// send posts the event, trying again if the receiver can't be reached or fails.
func (w *Webhook) send(e event) error {
	body, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	delay := w.retryDelay
	for attempt := 1; ; attempt++ {
		retry, err := w.post(body)
		if err == nil || !retry || attempt == attempts {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
}

func (w *Webhook) post(body []byte) (retry bool, err error) {
	req, err := http.NewRequest(http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("create request")
	}
	req.Header.Set("Content-Type", "application/cloudevents+json")
	if w.secret != "" {
		req.Header.Set("X-Webhook-Secret", w.secret)
	}

	resp, err := w.client.Do(req)
	if err != nil {
		// url.Error repeats the address, which may contain credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return true, err
	}
	resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		retry = resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
		return retry, fmt.Errorf("receiver answered with status %d", resp.StatusCode)
	}
	return false, nil
}
