// Copyright 2026 The ThunderID Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/thunder-id/thunderid/internal/system/config"
	"github.com/thunder-id/thunderid/internal/system/constants"
	syshttp "github.com/thunder-id/thunderid/internal/system/http"
)

// sinkPost is one value a sink received, with the key it was presented with.
type sinkPost struct {
	key, contentType string
	value            map[string]any
}

// fakeSink serves a value sink on loopback over plain http, answering each post with status.
type fakeSink struct {
	url    string
	mu     sync.Mutex
	posts  []sinkPost
	status int
	// failures makes the sink answer that many posts with failureStatus, 503 when unset, before it
	// answers with status.
	failures      int
	failureStatus int
}

func newFakeSink(t *testing.T) *fakeSink {
	t.Helper()
	s := &fakeSink{status: http.StatusAccepted}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var value map[string]any
		require.NoError(t, json.Unmarshal(raw, &value))
		s.mu.Lock()
		s.posts = append(s.posts, sinkPost{key: r.Header.Get(constants.ValueSinkKeyHeaderName),
			contentType: r.Header.Get(constants.ContentTypeHeaderName), value: value})
		status := s.status
		if s.failures > 0 {
			s.failures--
			status = http.StatusServiceUnavailable
			if s.failureStatus != 0 {
				status = s.failureStatus
			}
		}
		s.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	s.url = server.URL + "/capture/values"
	return s
}

// received returns the values the sink was posted, in order.
func (s *fakeSink) received() []sinkPost {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sinkPost(nil), s.posts...)
}

// sinkFor returns a sink client for the given URL built from an outbound factory that refuses private
// addresses, as a sink on an internal address is reached all the same.
func sinkFor(url string) *valueSink {
	return newValueSink(config.GatewayValueCaptureConfig{SinkURL: url,
		Auth: config.GatewayValueCaptureAuthConfig{APIKey: "the-sink-key"}},
		syshttp.Initialize(false))
}

func TestNoSinkIsBuiltWithoutASinkURL(t *testing.T) {
	assert.False(t, valueCaptureConfig().Enabled())
	assert.Nil(t, newValueSink(config.GatewayValueCaptureConfig{}, syshttp.Initialize(false)))
	assert.Nil(t, newValueSink(config.GatewayValueCaptureConfig{SinkURL: "http://sink",
		Auth: config.GatewayValueCaptureAuthConfig{APIKey: "k"}}, nil))
}

// A value is posted with the key, and the gateway it was captured for, to an internal http address.
func TestTheSinkReceivesAValueWithItsKeyAndGateway(t *testing.T) {
	sink := newFakeSink(t)
	capturedAt := time.Date(2026, 12, 4, 10, 15, 3, 123000000, time.FixedZone("x", 3600))

	refusal, err := sinkFor(sink.url).send(context.Background(), pendingValue{deploymentID: "dep-1",
		gatewayID: "gw-2", gatewayName: "dev", collection: collectionSecrets, name: "APP_SECRET",
		value: "the-secret", capturedAt: capturedAt})

	require.NoError(t, err)
	assert.Nil(t, refusal)
	posts := sink.received()
	require.Len(t, posts, 1)
	assert.Equal(t, "the-sink-key", posts[0].key)
	assert.Equal(t, constants.ContentTypeJSON, posts[0].contentType)
	assert.Equal(t, map[string]any{"deploymentId": "dep-1", "gatewayId": "gw-2", "gatewayName": "dev",
		"kind": "secret", "name": "APP_SECRET", "value": "the-secret",
		"capturedAt": "2026-12-04T09:15:03.123Z"}, posts[0].value)
}

// A filled value is marked, so the sink keeps a value it already holds under the name.
func TestTheSinkIsToldAValueWasFilled(t *testing.T) {
	sink := newFakeSink(t)

	_, err := sinkFor(sink.url).send(context.Background(), pendingValue{deploymentID: "dep-1",
		gatewayID: "gw-2", gatewayName: "dev", collection: collectionVariables, name: "APP_ID", value: "the-id",
		capturedAt: time.Now(), fill: true})

	require.NoError(t, err)
	posts := sink.received()
	require.Len(t, posts, 1)
	assert.Equal(t, true, posts[0].value["fill"])
}

// A 4xx answer is a refusal, except 401 and 403, which like any other failure are an error the value
// is sent again after: the sink did not accept the key, which an operator or a key rotation fixes.
func TestTheSinksAnswersMapOntoRefusalsAndErrors(t *testing.T) {
	for _, tc := range []struct {
		status  int
		refused bool
		failed  bool
	}{
		{status: http.StatusOK},
		{status: http.StatusNoContent},
		{status: http.StatusBadRequest, refused: true},
		{status: http.StatusNotFound, refused: true},
		{status: http.StatusRequestEntityTooLarge, refused: true},
		{status: http.StatusUnauthorized, failed: true},
		{status: http.StatusForbidden, failed: true},
		{status: http.StatusInternalServerError, failed: true},
		{status: http.StatusBadGateway, failed: true},
		{status: http.StatusNotModified, failed: true},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			sink := newFakeSink(t)
			sink.status = tc.status

			refusal, err := sinkFor(sink.url).send(context.Background(),
				pendingValue{collection: collectionVariables, name: "A", value: "1"})

			assert.Equal(t, tc.failed, err != nil)
			if tc.refused {
				require.NotNil(t, refusal)
				assert.Equal(t, tc.status, refusal.Status)
			} else {
				assert.Nil(t, refusal)
			}
		})
	}
}

// A sink that redirects is an error, and the redirect is not followed: a 302 would otherwise be
// repeated as a GET with no body, counted as delivered, and carry the key to wherever it points.
func TestASinkThatRedirectsIsAnErrorAndTheKeyStaysPut(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var mu sync.Mutex
			var reached []string
			elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				reached = append(reached, r.Method+" "+r.Header.Get(constants.ValueSinkKeyHeaderName))
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(elsewhere.Close)
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, elsewhere.URL+"/capture/values", status)
			}))
			t.Cleanup(sink.Close)

			refusal, err := sinkFor(sink.URL).send(context.Background(),
				pendingValue{collection: collectionSecrets, name: "A", value: "1"})

			assert.Error(t, err, "a redirect was taken as delivered")
			assert.Nil(t, refusal)
			mu.Lock()
			defer mu.Unlock()
			assert.Empty(t, reached, "the redirect was followed")
		})
	}
}

// A sink that cannot be reached is an error.
func TestASinkThatRefusesTheConnectionIsAnError(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	refusal, err := sinkFor(url).send(context.Background(),
		pendingValue{collection: collectionVariables, name: "A", value: "1"})

	assert.Error(t, err)
	assert.Nil(t, refusal)
}

// A sink that does not answer in time is an error.
func TestASinkThatDoesNotAnswerInTimeIsAnError(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	refusal, err := sinkFor(server.URL).send(ctx, pendingValue{collection: collectionVariables, name: "A",
		value: "1"})

	assert.Error(t, err)
	assert.Nil(t, refusal)
}
