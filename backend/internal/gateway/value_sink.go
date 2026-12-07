// Copyright 2026 The ThunderID Authors
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/thunder-id/thunderid/internal/system/config"
	serverconst "github.com/thunder-id/thunderid/internal/system/constants"
	syshttp "github.com/thunder-id/thunderid/internal/system/http"
)

// maxSinkAnswer bounds how much of the sink's answer is read before the connection is let go.
const maxSinkAnswer = 64 << 10

// Kinds of value the sink is told a captured value is.
const (
	sinkKindVariable = "variable"
	sinkKindSecret   = "secret"
)

// valueSink posts each captured value to the sink gateway.value_capture names, instead of the capture
// writing it to the first gateway's store. Delivering it to the gateway is then the sink's work.
type valueSink struct {
	url    string
	key    string
	client syshttp.HTTPClientInterface
}

// sinkValue is the body one captured value is posted to the sink with, naming the gateway it is for.
// Fill marks a value the start-up fill put, which the sink stores only when it holds no value under
// the name.
type sinkValue struct {
	DeploymentID string    `json:"deploymentId"`
	GatewayID    string    `json:"gatewayId"`
	GatewayName  string    `json:"gatewayName"`
	Kind         string    `json:"kind"`
	Name         string    `json:"name"`
	Value        string    `json:"value"`
	CapturedAt   time.Time `json:"capturedAt"`
	Fill         bool      `json:"fill,omitempty"`
}

// newValueSink returns the sink gateway.value_capture names, or nil when none is configured. The sink
// is reached on any address, since only the operator sets it, and a redirect is never followed, so
// the value and the key go nowhere else.
func newValueSink(cfg config.GatewayValueCaptureConfig, outbound syshttp.OutboundClientFactoryInterface) *valueSink {
	if !cfg.Enabled() || outbound == nil {
		return nil
	}
	return &valueSink{url: cfg.SinkURL, key: cfg.Auth.APIKey,
		client: outbound.NewUnguardedHTTPClientWithoutRedirects(captureTimeout)}
}

// send posts one captured value to the sink. A 2xx answer means the sink holds it. A 4xx answer is a
// refusal that sending again cannot change, except 401 and 403: the sink did not accept the key, which
// the operator correcting it or a key rotation finishing does change, so the value is not dropped.
// Any other answer, a redirect included, or none, is an error the value is sent again after.
func (s *valueSink) send(ctx context.Context, v pendingValue) (*StoreRefusal, error) {
	kind := sinkKindVariable
	if v.collection == collectionSecrets {
		kind = sinkKindSecret
	}
	body, err := json.Marshal(sinkValue{DeploymentID: v.deploymentID, GatewayID: v.gatewayID,
		GatewayName: v.gatewayName, Kind: kind, Name: v.name, Value: v.value, CapturedAt: v.capturedAt.UTC(),
		Fill: v.fill})
	if err != nil {
		return nil, fmt.Errorf("failed to encode a captured value for the sink: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("failed to build the request to the value sink: %w", err)
	}
	req.Header.Set(serverconst.ContentTypeHeaderName, serverconst.ContentTypeJSON)
	req.Header.Set(serverconst.ValueSinkKeyHeaderName, s.key)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to reach the value sink: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxSinkAnswer))

	switch {
	case resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices:
		return nil, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("the value sink did not accept its key, status %d", resp.StatusCode)
	case resp.StatusCode >= http.StatusBadRequest && resp.StatusCode < http.StatusInternalServerError:
		return &StoreRefusal{Status: resp.StatusCode}, nil
	default:
		return nil, fmt.Errorf("the value sink answered with status %d", resp.StatusCode)
	}
}
