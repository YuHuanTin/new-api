package middleware

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
)

const (
	RouteTagKey   = "route_tag"
	RouteTagRelay = "relay"
)

func RouteTag(tag string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(RouteTagKey, tag)
		// 仅对 relay 数据转发请求挂载传输测速，网页与管理 API 不做任何包装。
		if tag == RouteTagRelay {
			AttachTransferMetrics(c)
		}
		c.Next()
	}
}

type preReadTransferMetricsKey struct{}

// withPreReadTransferMetrics 保存预读原始请求体（如 LOCAL_DEBUG=1）时采集到的测速对象。
func withPreReadTransferMetrics(ctx context.Context, metrics *common.TransferMetrics) context.Context {
	return context.WithValue(ctx, preReadTransferMetricsKey{}, metrics)
}

// AttachTransferMetrics 幂等地为当前请求挂载四向传输测速器并包装原始请求体与响应写入器。
func AttachTransferMetrics(c *gin.Context) *common.TransferMetrics {
	if c == nil {
		return nil
	}
	if existing := common.GetTransferMetrics(c); existing != nil {
		return existing
	}
	var metrics *common.TransferMetrics
	preRead := false
	if c.Request != nil {
		if m, ok := c.Request.Context().Value(preReadTransferMetricsKey{}).(*common.TransferMetrics); ok && m != nil {
			metrics = m
			preRead = true
		}
	}
	if metrics == nil {
		metrics = common.NewTransferMetrics()
	}
	c.Set(common.KeyTransferMetrics, metrics)
	// 若请求体已被预读中间件（如 LOCAL_DEBUG=1）包裹测速，则不再对内存副本重复包装。
	if !preRead && c.Request != nil && c.Request.Body != nil && c.Request.Body != http.NoBody {
		c.Request.Body = metrics.WrapClientRequestBody(c.Request.Body)
	}
	if c.Writer != nil {
		c.Writer = &transferResponseWriter{
			ResponseWriter: c.Writer,
			metrics:        metrics,
		}
	}
	return metrics
}

type transferResponseWriter struct {
	gin.ResponseWriter
	metrics *common.TransferMetrics
}

// Unwrap 保留底层 ResponseWriter 链，兼容 FlushError 与保活写入器。
func (w *transferResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *transferResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return w.ResponseWriter.Write(p)
	}
	before := time.Now()
	n, err := w.ResponseWriter.Write(p)
	w.metrics.RecordClientReceive(before, time.Now(), n, err == nil)
	return n, err
}

func (w *transferResponseWriter) WriteString(s string) (int, error) {
	if len(s) == 0 {
		return w.ResponseWriter.WriteString(s)
	}
	before := time.Now()
	n, err := w.ResponseWriter.WriteString(s)
	w.metrics.RecordClientReceive(before, time.Now(), n, err == nil)
	return n, err
}

func (w *transferResponseWriter) Flush() {
	w.ResponseWriter.Flush()
	w.metrics.MarkClientReceiveFlush(time.Now())
}

// formatByteUnit 按二进制单位格式化字节数或速率。
func formatByteUnit(value float64, suffix string) string {
	switch {
	case value >= 1<<30:
		return fmt.Sprintf("%.2fGB%s", value/(1<<30), suffix)
	case value >= 1<<20:
		return fmt.Sprintf("%.2fMB%s", value/(1<<20), suffix)
	case value >= 1<<10:
		return fmt.Sprintf("%.2fKB%s", value/(1<<10), suffix)
	case suffix != "" && value >= 1:
		return fmt.Sprintf("%.0fB%s", value, suffix)
	case suffix != "":
		return fmt.Sprintf("%.2fB%s", value, suffix)
	default:
		return fmt.Sprintf("%dB", int64(value))
	}
}

func formatTransferSpeed(bytesPerSec float64, ok bool) string {
	if !ok || bytesPerSec <= 0 || math.IsNaN(bytesPerSec) || math.IsInf(bytesPerSec, 0) {
		return "-"
	}
	return formatByteUnit(bytesPerSec, "/s")
}

func SetUpLogger(server *gin.Engine) {
	server.Use(redactTaskArtifactAccessQuery())
	server.Use(gin.LoggerWithConfig(gin.LoggerConfig{
		Output: common.LogWriter,
		Formatter: func(param gin.LogFormatterParams) string {
			var requestID string
			var metrics *common.TransferMetrics
			if param.Keys != nil {
				requestID, _ = param.Keys[common.RequestIdKey].(string)
				metrics, _ = param.Keys[common.KeyTransferMetrics].(*common.TransferMetrics)
			}
			tag, _ := param.Keys[RouteTagKey].(string)
			if tag == "" {
				tag = "web"
			}
			path := param.Path
			// OAuth callbacks carry one-time codes and state in the query string.
			// Redact the log value only; the handler still needs the original query.
			if strings.HasPrefix(path, "/api/oauth/") || strings.HasPrefix(path, "/oauth/") {
				path, _, _ = strings.Cut(path, "?")
			} else if param.Request.URL.RawQuery != "" {
				query := param.Request.URL.Query().Encode()
				path = param.Request.URL.EscapedPath() + relaycommon.SanitizeURLForLog("?"+query)
			} else {
				// param.Path keeps the query the request arrived with, including a
				// credential a handler took out of it, as the Gemini API routes do
				// with ?key=.
				path = param.Request.URL.Path
			}
			// 优先使用实际读取到的请求体大小（兼容 chunked 及解压后场景），否则回退到 Content-Length
			reqSizeBytes := int64(-1)
			if param.Keys != nil {
				if size, ok := param.Keys[common.KeyRequestBodySize].(int64); ok && size >= 0 {
					reqSizeBytes = size
				}
			}
			if reqSizeBytes < 0 && param.Request != nil && param.Request.ContentLength >= 0 {
				reqSizeBytes = param.Request.ContentLength
			}
			if reqSizeBytes < 0 && metrics != nil && metrics.ClientSendBytes() > 0 {
				reqSizeBytes = metrics.ClientSendBytes()
			}
			reqSize := "-"
			if reqSizeBytes >= 0 {
				reqSize = formatByteUnit(float64(reqSizeBytes), "")
			}
			// 仅在挂载了测速器的中继请求上追加 [CS,US,UR,CR]，非数据请求保持原格式。
			sizeCol := fmt.Sprintf("%9s", reqSize)
			if metrics != nil {
				cs := formatTransferSpeed(metrics.ClientSendSpeed())
				us := formatTransferSpeed(metrics.UpstreamSendSpeed())
				ur := formatTransferSpeed(metrics.UpstreamReceiveSpeed())
				cr := formatTransferSpeed(metrics.ClientReceiveSpeed())
				sizeCol = fmt.Sprintf("%s[CS:%s,US:%s,UR:%s,CR:%s]", reqSize, cs, us, ur, cr)
			}
			return fmt.Sprintf("[GIN] %s | %s | %s | %3d | %13v | %15s | %s | %7s %s\n",
				param.TimeStamp.Format("2006/01/02 - 15:04:05"),
				tag,
				requestID,
				param.StatusCode,
				param.Latency,
				param.ClientIP,
				sizeCol,
				param.Method,
				path,
			)
		},
	}))
}
