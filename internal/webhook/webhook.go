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
)

// Webhook sends a CloudEvents message in the structured JSON format for every pushed tag.
// See https://github.com/cloudevents/spec/blob/v1.0.2/cloudevents/formats/json-format.md
type Webhook struct {
	url    string
	secret string
	client *http.Client
	// retryDelay is the pause after the first failed attempt. It doubles after each one that follows.
	retryDelay time.Duration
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
	return &Webhook{
		url:        address,
		secret:     secret,
		client:     &http.Client{Timeout: timeout},
		retryDelay: time.Second,
	}, nil
}

// Pushed sends the message about a pushed tag in the background, so the push neither waits for it nor fails with it.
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

	go func() {
		log := logrus.WithField("image", ref.String())
		if err := w.send(context.Background(), e); err != nil {
			log.WithError(err).Error("Failed to send webhook about pushed image.")
			return
		}
		log.Debug("Sent webhook about pushed image.")
	}()
}

// send posts the event, trying again if the receiver can't be reached or fails.
func (w *Webhook) send(ctx context.Context, e event) error {
	body, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("marshal event: %w", err)
	}

	delay := w.retryDelay
	for attempt := 1; ; attempt++ {
		retry, err := w.post(ctx, body)
		if err == nil || !retry || attempt == attempts {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
}

func (w *Webhook) post(ctx context.Context, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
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
