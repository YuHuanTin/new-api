package common

import (
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const KeyTransferMetrics = "key_transfer_metrics"

// GetTransferMetrics 返回当前请求的传输测速对象；上下文为空或未挂载时返回 nil。
func GetTransferMetrics(c *gin.Context) *TransferMetrics {
	if c == nil {
		return nil
	}
	value, ok := c.Get(KeyTransferMetrics)
	if !ok {
		return nil
	}
	metrics, _ := value.(*TransferMetrics)
	return metrics
}

// readTransferMeter 用于统计读方向（CS、UR）从首包到结束的传输速度。
type readTransferMeter struct {
	mu              sync.Mutex
	totalBytes      int64
	firstChunkBytes int64
	firstReadStart  time.Time
	firstPacketAt   time.Time
	endAt           time.Time
	hasFirstPacket  bool
	dataChunks      int
}

func (m *readTransferMeter) RecordRead(before, after time.Time, n int, err error) {
	if n <= 0 && err != io.EOF {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > 0 {
		m.totalBytes += int64(n)
		m.dataChunks++
		if !m.hasFirstPacket {
			m.hasFirstPacket = true
			m.firstReadStart = before
			m.firstPacketAt = after
			m.firstChunkBytes = int64(n)
		}
		if after.After(m.endAt) {
			m.endAt = after
		}
	}
	if err == io.EOF && m.hasFirstPacket && after.After(m.endAt) {
		m.endAt = after
	}
}

func (m *readTransferMeter) TotalBytes() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.totalBytes
}

func (m *readTransferMeter) SpeedBytesPerSec() (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.hasFirstPacket || m.totalBytes <= 0 {
		return 0, false
	}
	// 多包场景只计算首包到达后的字节与耗时，排除首包前等待（如 LLM TTFT）。
	// 同 tick 时不回退到 firstReadStart，避免把 TTFT 混入速度计算。
	if m.dataChunks >= 2 {
		bytesAfterFirst := m.totalBytes - m.firstChunkBytes
		elapsed := m.endAt.Sub(m.firstPacketAt)
		if elapsed > 0 && bytesAfterFirst > 0 {
			return float64(bytesAfterFirst) / elapsed.Seconds(), true
		}
		return 0, false
	}
	elapsed := m.endAt.Sub(m.firstReadStart)
	if elapsed > 0 {
		return float64(m.totalBytes) / elapsed.Seconds(), true
	}
	return 0, false
}

// writeTransferMeter 用于统计写/发方向（US、CR）从首次写入到结束的传输速度。
type writeTransferMeter struct {
	mu           sync.Mutex
	totalBytes   int64
	startedAt    time.Time
	endAt        time.Time
	started      bool
	pendingFlush bool // 仅在最近一次写入成功且尚未 Flush/完成时允许推进 endAt，防止断连后误推进
}

func (m *writeTransferMeter) RecordWrite(before, after time.Time, n int, canFlush bool) {
	if n <= 0 && canFlush {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n <= 0 {
		// 写入失败（canFlush=false）时清除待 Flush 标记，避免后续无效 Flush 污染结束时间。
		m.pendingFlush = false
		return
	}
	m.totalBytes += int64(n)
	if !m.started {
		m.started = true
		m.startedAt = before
	}
	if after.After(m.endAt) {
		m.endAt = after
	}
	m.pendingFlush = canFlush
}

// AdvanceEnd 推进已开始的写入结束时间，同时保留 pendingFlush 供后续完成事件确认。
func (m *writeTransferMeter) AdvanceEnd(at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started && at.After(m.endAt) {
		m.endAt = at
	}
}

// MarkFlushed 在存在待确认写入时推进结束时间并清除标记，避免重复 Flush 或断连后的 Flush 污染速度。
func (m *writeTransferMeter) MarkFlushed(at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.started && m.pendingFlush {
		if at.After(m.endAt) {
			m.endAt = at
		}
		m.pendingFlush = false
	}
}

func (m *writeTransferMeter) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.totalBytes = 0
	m.startedAt = time.Time{}
	m.endAt = time.Time{}
	m.started = false
	m.pendingFlush = false
}

func (m *writeTransferMeter) SpeedBytesPerSec() (float64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started || m.totalBytes <= 0 {
		return 0, false
	}
	elapsed := m.endAt.Sub(m.startedAt)
	if elapsed <= 0 {
		return 0, false
	}
	return float64(m.totalBytes) / elapsed.Seconds(), true
}

// UpstreamTransferAttempt 记录单次上游 HTTP 往返的发送（US）与接收（UR）速率。
type UpstreamTransferAttempt struct {
	send writeTransferMeter
	recv readTransferMeter
}

func (a *UpstreamTransferAttempt) RecordSend(before, after time.Time, n int) {
	a.send.RecordWrite(before, after, n, true)
}

func (a *UpstreamTransferAttempt) AdvanceSendEnd(at time.Time) {
	a.send.AdvanceEnd(at)
}

func (a *UpstreamTransferAttempt) MarkSendDone(at time.Time) {
	a.send.MarkFlushed(at)
}

func (a *UpstreamTransferAttempt) ResetSend() {
	a.send.Reset()
}

func (a *UpstreamTransferAttempt) RecordRecv(before, after time.Time, n int, err error) {
	a.recv.RecordRead(before, after, n, err)
}

// RecordBodyRead 统一记录上游请求体（US）或响应体（UR）单次 Read 的字节与耗时。
func (a *UpstreamTransferAttempt) RecordBodyRead(isResponse bool, before, after time.Time, n int, err error) {
	if isResponse {
		a.recv.RecordRead(before, after, n, err)
		return
	}
	if n > 0 {
		a.send.RecordWrite(before, after, n, err == nil || err == io.EOF)
	} else if err != nil && err != io.EOF {
		a.send.RecordWrite(before, after, 0, false)
	}
	if err == io.EOF {
		a.send.AdvanceEnd(after)
	}
}

// ClientTrace 返回用于跟踪传输层重试与发送完成的 ClientTrace。
func (a *UpstreamTransferAttempt) ClientTrace() *httptrace.ClientTrace {
	return &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) {
			a.ResetSend()
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			// 仅在请求成功写完时推进 US 结束时间，避免断连或写超时污染速率。
			if info.Err == nil {
				a.MarkSendDone(time.Now())
			}
		},
	}
}

func (a *UpstreamTransferAttempt) SendSpeed() (float64, bool) {
	return a.send.SpeedBytesPerSec()
}

func (a *UpstreamTransferAttempt) RecvSpeed() (float64, bool) {
	return a.recv.SpeedBytesPerSec()
}

// TransferMetrics 保存单次中继请求的四向传输速率：
// CS（客户端上传）、US（网关发送到上游）、UR（网关接收上游）、CR（客户端接收）。
type TransferMetrics struct {
	clientSend readTransferMeter
	clientRecv writeTransferMeter
	mu         sync.Mutex
	upstream   *UpstreamTransferAttempt
}

func NewTransferMetrics() *TransferMetrics {
	return &TransferMetrics{}
}

func (m *TransferMetrics) WrapClientRequestBody(body io.ReadCloser) io.ReadCloser {
	if body == nil || body == http.NoBody {
		return body
	}
	return &clientRequestBodyReader{
		ReadCloser: body,
		metrics:    m,
	}
}

func (m *TransferMetrics) RecordClientSend(before, after time.Time, n int, err error) {
	m.clientSend.RecordRead(before, after, n, err)
}

func (m *TransferMetrics) RecordClientReceive(before, after time.Time, n int, canFlush bool) {
	m.clientRecv.RecordWrite(before, after, n, canFlush)
}

func (m *TransferMetrics) MarkClientReceiveFlush(at time.Time) {
	m.clientRecv.MarkFlushed(at)
}

func (m *TransferMetrics) StartUpstreamAttempt() *UpstreamTransferAttempt {
	attempt := &UpstreamTransferAttempt{}
	m.mu.Lock()
	m.upstream = attempt
	m.mu.Unlock()
	return attempt
}

func (m *TransferMetrics) ClientSendBytes() int64 {
	return m.clientSend.TotalBytes()
}

func (m *TransferMetrics) ClientSendSpeed() (float64, bool) {
	return m.clientSend.SpeedBytesPerSec()
}

func (m *TransferMetrics) ClientReceiveSpeed() (float64, bool) {
	return m.clientRecv.SpeedBytesPerSec()
}

func (m *TransferMetrics) UpstreamSendSpeed() (float64, bool) {
	m.mu.Lock()
	attempt := m.upstream
	m.mu.Unlock()
	if attempt == nil {
		return 0, false
	}
	return attempt.SendSpeed()
}

func (m *TransferMetrics) UpstreamReceiveSpeed() (float64, bool) {
	m.mu.Lock()
	attempt := m.upstream
	m.mu.Unlock()
	if attempt == nil {
		return 0, false
	}
	return attempt.RecvSpeed()
}

type clientRequestBodyReader struct {
	io.ReadCloser
	metrics *TransferMetrics
}

func (r *clientRequestBodyReader) Read(p []byte) (int, error) {
	before := time.Now()
	n, err := r.ReadCloser.Read(p)
	r.metrics.RecordClientSend(before, time.Now(), n, err)
	return n, err
}
