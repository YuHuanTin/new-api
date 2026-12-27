package service

import (
	"io"
	"net/http"
	"net/http/httptrace"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

// WithUpstreamTransferMetrics 为未经过 WithUpstreamCapture 的上游请求包装客户端，
// 用于记录网关与上游之间的发送（US）和接收（UR）速率。
func WithUpstreamTransferMetrics(c *gin.Context, client *http.Client) *http.Client {
	if c == nil || client == nil {
		return client
	}
	metrics := common.GetTransferMetrics(c)
	if metrics == nil {
		return client
	}
	clone := *client
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	clone.Transport = &upstreamTransferTransport{base: base, metrics: metrics}
	return &clone
}

type upstreamTransferTransport struct {
	base    http.RoundTripper
	metrics *common.TransferMetrics
}

func (t *upstreamTransferTransport) CloseIdleConnections() { closeIdleConnections(t.base) }

func (t *upstreamTransferTransport) RoundTrip(original *http.Request) (*http.Response, error) {
	attempt := t.metrics.StartUpstreamAttempt()
	req := original.WithContext(httptrace.WithClientTrace(original.Context(), attempt.ClientTrace()))
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = &upstreamTransferBody{ReadCloser: req.Body, attempt: attempt}
	}
	if original.GetBody != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			body, err := original.GetBody()
			if err != nil {
				return nil, err
			}
			return &upstreamTransferBody{ReadCloser: body, attempt: attempt}, nil
		}
	}
	resp, err := t.base.RoundTrip(req)
	if resp == nil {
		return resp, err
	}
	if resp.Body != nil && resp.Body != http.NoBody {
		resp.Body = &upstreamTransferBody{ReadCloser: resp.Body, attempt: attempt, response: true}
	}
	return resp, err
}

type upstreamTransferBody struct {
	io.ReadCloser
	attempt  *common.UpstreamTransferAttempt
	response bool
}

func (b *upstreamTransferBody) Read(p []byte) (int, error) {
	before := time.Now()
	n, err := b.ReadCloser.Read(p)
	b.attempt.RecordBodyRead(b.response, before, time.Now(), n, err)
	return n, err
}
