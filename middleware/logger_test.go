package middleware

import (
	"bytes"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetUpLoggerMasksQueryCredentials(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	for _, tc := range []struct{ target, loggedPath string }{
		{"/v1/models?%6bey=first&key=second&API-Key=third&session_token=fourth&alt=sse",
			"/v1/models?API-Key=%2A%2A%2Amasked%2A%2A%2A&alt=sse&key=%2A%2A%2Amasked%2A%2A%2A&session_token=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models%23test%25?key=#secret&alt=#sse",
			"/v1/models%23test%25?alt=%23sse&key=%2A%2A%2Amasked%2A%2A%2A"},
		{"//v1%2Fmodels?key=secret", "//v1%2Fmodels?key=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models?key=bad%ZZ&%ZZ=bad&token=bad;other=true&alt=sse", "/v1/models?alt=sse"},
		{"/v1/models?key=bad%ZZ", "/v1/models?"},
		{"/v1/models?alt=sse&api-version=2024-02-01", "/v1/models?alt=sse&api-version=2024-02-01"},
		{"/api/verification?turnstile=private-code", "/api/verification?turnstile=%2A%2A%2Amasked%2A%2A%2A"},
		{"/v1/models", "/v1/models"},
		{"/%61pi/oauth/test?code=secret&state=secret", "/api/oauth/test"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			request := httptest.NewRequest(http.MethodGet, tc.target, nil)
			originalURL := *request.URL
			router.NoRoute(func(c *gin.Context) {
				assert.Equal(t, originalURL, *c.Request.URL)
				assert.Equal(t, tc.target, c.Request.RequestURI)
				c.Status(http.StatusUnauthorized)
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)

			require.Equal(t, http.StatusUnauthorized, response.Code)
			_, loggedPath, found := strings.Cut(strings.TrimSuffix(output.String(), "\n"), "GET ")
			require.True(t, found)
			assert.Equal(t, tc.loggedPath, loggedPath)
			assert.Equal(t, originalURL, *request.URL)
			assert.Equal(t, tc.target, request.RequestURI)
		})
	}
}

func TestAccessAndPanicLogsFollowLogRotation(t *testing.T) {
	previousMode, previousWriter, previousErrorWriter := gin.Mode(), gin.DefaultWriter, gin.DefaultErrorWriter
	previousLogDir := *common.LogDir
	gin.SetMode(gin.TestMode)
	*common.LogDir = t.TempDir()
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter, gin.DefaultErrorWriter = previousWriter, previousErrorWriter
		*common.LogDir = previousLogDir
	})

	logger.SetupLogger()
	router := gin.New()
	router.Use(PanicRecover())
	SetUpLogger(router)
	router.GET("/ok/:step", func(c *gin.Context) { c.Status(http.StatusNoContent) })
	router.GET("/panic", func(c *gin.Context) { panic("rotation-panic-marker") })

	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok/before-rotation", nil))
	content, err := os.ReadFile(logger.GetCurrentLogPath())
	require.NoError(t, err)
	assert.Contains(t, string(content), "/ok/before-rotation")

	// Rotation closes the file the middleware saw at startup. The new file may
	// reuse the old name when both calls land in the same second; the checks
	// below hold either way because only the new descriptor stays open.
	logger.SetupLogger()
	router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ok/after-rotation", nil))
	panicResponse := httptest.NewRecorder()
	router.ServeHTTP(panicResponse, httptest.NewRequest(http.MethodGet, "/panic", nil))
	require.Equal(t, http.StatusInternalServerError, panicResponse.Code)

	content, err = os.ReadFile(logger.GetCurrentLogPath())
	require.NoError(t, err)
	assert.Contains(t, string(content), "/ok/after-rotation")
	assert.Contains(t, string(content), "[Recovery]")
	assert.Contains(t, string(content), "rotation-panic-marker\n")
	assert.Contains(t, string(content), "middleware/logger_test.go")
}

func TestSetUpLoggerOmitsQueryCredentialsTakenOutByHandlers(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	for _, tc := range []struct{ target, loggedPath string }{
		{"/v1beta/models/veo:predictLongRunning?key=sk-secret", "/v1beta/models/veo:predictLongRunning"},
		{"/v1beta/models/veo:predictLongRunning?key=sk-secret&alt=sse", "/v1beta/models/veo:predictLongRunning?alt=sse"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			router.POST("/v1beta/models/:action", NativeRouteCredential("google"), func(c *gin.Context) {
				c.Status(http.StatusNoContent)
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, tc.target, nil))

			require.Equal(t, http.StatusNoContent, response.Code)
			assert.NotContains(t, output.String(), "sk-secret")
			_, loggedPath, found := strings.Cut(strings.TrimSuffix(output.String(), "\n"), "POST ")
			require.True(t, found)
			assert.Equal(t, tc.loggedPath, loggedPath)
		})
	}
}

func TestSetUpLoggerLogsRequestSize(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	for _, tc := range []struct {
		name          string
		method        string
		body          []byte
		contentLength int64
		readBody      bool
		wantSizeCol   string
	}{
		{
			name:          "empty GET request",
			method:        http.MethodGet,
			contentLength: 0,
			wantSizeCol:   "|        0B |",
		},
		{
			name:          "fixed content-length without reading body",
			method:        http.MethodPost,
			body:          bytes.Repeat([]byte("a"), 2048),
			contentLength: 2048,
			wantSizeCol:   "|    2.00KB |",
		},
		{
			name:          "chunked body read via BodyStorage and cleaned up",
			method:        http.MethodPost,
			body:          bytes.Repeat([]byte("b"), 1<<20),
			contentLength: -1,
			readBody:      true,
			wantSizeCol:   "|    1.00MB |",
		},
		{
			name:          "unknown chunked size when body not read",
			method:        http.MethodPost,
			body:          []byte("unread"),
			contentLength: -1,
			wantSizeCol:   "|         - |",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			router.Use(BodyStorageCleanup())
			router.Handle(tc.method, "/v1/chat/completions", func(c *gin.Context) {
				if tc.readBody {
					bs, err := common.GetBodyStorage(c)
					require.NoError(t, err)
					require.Equal(t, int64(len(tc.body)), bs.Size())
				}
				c.Status(http.StatusOK)
			})

			req := httptest.NewRequest(tc.method, "/v1/chat/completions", bytes.NewReader(tc.body))
			req.ContentLength = tc.contentLength
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)

			require.Equal(t, http.StatusOK, resp.Code)
			assert.Contains(t, output.String(), tc.wantSizeCol)
			assert.NotContains(t, output.String(), "[CS:")
		})
	}
}

func TestTransferMetricsSpeedCalculation(t *testing.T) {
	base := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)

	t.Run("多包读取排除首包前等待时间", func(t *testing.T) {
		m := common.NewTransferMetrics()
		// 首包前等待 5s，之后 2s 内再接收 2MB -> 1MB/s。
		m.RecordClientSend(base, base.Add(5*time.Second), 512, nil)
		m.RecordClientSend(base.Add(5*time.Second), base.Add(6*time.Second), 1<<20, nil)
		m.RecordClientSend(base.Add(6*time.Second), base.Add(7*time.Second), 1<<20, io.EOF)

		speed, ok := m.ClientSendSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(1<<20), speed, 1e-6)
		assert.Equal(t, int64(512+(2<<20)), m.ClientSendBytes())
	})

	t.Run("多包同 tick 时不回退到首包开始时间避免混入 TTFT", func(t *testing.T) {
		m := common.NewTransferMetrics()
		// 首包等待 5s 后到达，后续分片在同一时钟 tick 到达。
		m.RecordClientSend(base, base.Add(5*time.Second), 512, nil)
		m.RecordClientSend(base.Add(5*time.Second), base.Add(5*time.Second), 1024, io.EOF)

		_, ok := m.ClientSendSpeed()
		assert.False(t, ok)
	})

	t.Run("单包场景回退到首包读取开始时间并计入后续 EOF", func(t *testing.T) {
		m := common.NewTransferMetrics()
		m.RecordClientSend(base, base.Add(500*time.Millisecond), 1024, nil)
		// 500ms 后收到单独的 0, io.EOF，总耗时 1s -> 1024 B/s。
		m.RecordClientSend(base.Add(500*time.Millisecond), base.Add(1*time.Second), 0, io.EOF)

		speed, ok := m.ClientSendSpeed()
		require.True(t, ok)
		assert.InDelta(t, 1024.0, speed, 1e-6)
	})

	t.Run("中途断连不推进读方向结束时间", func(t *testing.T) {
		m := common.NewTransferMetrics()
		m.RecordClientSend(base, base.Add(1*time.Second), 512, nil)
		m.RecordClientSend(base.Add(1*time.Second), base.Add(2*time.Second), 1<<20, nil)
		// 挂起 10s 后意外断开，不应把这 10s 算进传输耗时。
		m.RecordClientSend(base.Add(2*time.Second), base.Add(12*time.Second), 0, io.ErrUnexpectedEOF)

		speed, ok := m.ClientSendSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(1<<20), speed, 1e-6)
	})

	t.Run("零耗时与空读取返回无效", func(t *testing.T) {
		m := common.NewTransferMetrics()
		_, ok := m.ClientSendSpeed()
		assert.False(t, ok)

		m.RecordClientSend(base, base, 100, io.EOF)
		_, ok = m.ClientSendSpeed()
		assert.False(t, ok)
	})

	t.Run("写方向忽略首次写入前的 Flush 及写入失败后的 Flush", func(t *testing.T) {
		m := common.NewTransferMetrics()
		// 写入 body 前的早期 Flush 不应启动计时。
		m.MarkClientReceiveFlush(base)
		_, ok := m.ClientReceiveSpeed()
		assert.False(t, ok)

		m.RecordClientReceive(base.Add(10*time.Second), base.Add(10*time.Second+500*time.Millisecond), 2<<20, true)
		m.RecordClientReceive(base.Add(11*time.Second), base.Add(12*time.Second), 2<<20, true)
		// 正常 Flush 确认写入完成。
		m.MarkClientReceiveFlush(base.Add(12 * time.Second))
		// 断连后写入失败，以及随后的无效 Flush，都不应推进结束时间。
		m.RecordClientReceive(base.Add(12*time.Second), base.Add(20*time.Second), 0, false)
		m.MarkClientReceiveFlush(base.Add(25 * time.Second))

		speed, ok := m.ClientReceiveSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(2<<20), speed, 1e-6)
	})

	t.Run("写入部分字节后报错会阻止后续 Flush 污染速率", func(t *testing.T) {
		m := common.NewTransferMetrics()
		m.RecordClientReceive(base, base.Add(1*time.Second), 1<<20, false)
		m.MarkClientReceiveFlush(base.Add(10 * time.Second))

		speed, ok := m.ClientReceiveSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(1<<20), speed, 1e-6)
	})

	t.Run("传输层重试重置发送计数且保留最后一次上游尝试", func(t *testing.T) {
		m := common.NewTransferMetrics()
		first := m.StartUpstreamAttempt()
		first.RecordSend(base, base.Add(1*time.Second), 100)
		first.RecordRecv(base, base.Add(1*time.Second), 200, io.EOF)

		second := m.StartUpstreamAttempt()
		// 模拟旧连接发送失败后通过 GotConn 重置。
		second.RecordSend(base, base.Add(5*time.Second), 9999)
		second.ResetSend()
		second.RecordSend(base.Add(6*time.Second), base.Add(7*time.Second), 4<<20)
		second.MarkSendDone(base.Add(8 * time.Second))
		// 模拟接收首包等待 3s 后，1s 内再接收 1MB。
		second.RecordRecv(base.Add(8*time.Second), base.Add(11*time.Second), 256, nil)
		second.RecordRecv(base.Add(11*time.Second), base.Add(12*time.Second), 1<<20, io.EOF)

		us, ok := m.UpstreamSendSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(2<<20), us, 1e-6)

		ur, ok := m.UpstreamReceiveSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(1<<20), ur, 1e-6)
	})

	t.Run("WroteRequest 失败时不推进 US 结束时间", func(t *testing.T) {
		m := common.NewTransferMetrics()
		attempt := m.StartUpstreamAttempt()
		attempt.RecordBodyRead(false, base, base.Add(1*time.Second), 1<<20, nil)
		// 写入失败/超时触发 WroteRequest(Err != nil)，不应把耗时拉长。
		attempt.RecordBodyRead(false, base.Add(1*time.Second), base.Add(15*time.Second), 0, io.ErrUnexpectedEOF)
		attempt.ClientTrace().WroteRequest(httptrace.WroteRequestInfo{Err: io.ErrUnexpectedEOF})

		us, ok := m.UpstreamSendSpeed()
		require.True(t, ok)
		assert.InDelta(t, float64(1<<20), us, 1e-6)
	})

	t.Run("GetTransferMetrics 对 nil 上下文安全", func(t *testing.T) {
		assert.Nil(t, common.GetTransferMetrics(nil))
	})
}

func TestFormatTransferSpeed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		speed float64
		ok    bool
		want  string
	}{
		{"not ok", 100, false, "-"},
		{"zero", 0, true, "-"},
		{"negative", -5, true, "-"},
		{"nan", math.NaN(), true, "-"},
		{"inf", math.Inf(1), true, "-"},
		{"sub-byte", 0.75, true, "0.75B/s"},
		{"bytes", 512.4, true, "512B/s"},
		{"kilobytes", 2.5 * (1 << 10), true, "2.50KB/s"},
		{"megabytes", 3.25 * (1 << 20), true, "3.25MB/s"},
		{"gigabytes", 1.5 * (1 << 30), true, "1.50GB/s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatTransferSpeed(tc.speed, tc.ok))
		})
	}
}

func TestSetUpLoggerLogsAllFourTransferSpeeds(t *testing.T) {
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	payload := bytes.Repeat([]byte("x"), 64<<10)
	respPayload := bytes.Repeat([]byte("y"), 64<<10)
	// 在 Windows 回环测试等耗时极短场景下，等待单调时钟推进一个 tick 以避免耗时为 0。
	waitTick := func() {
		start := time.Now()
		for !time.Now().After(start) {
			runtime.Gosched()
		}
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(respPayload[:len(respPayload)/2])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		waitTick()
		_, _ = w.Write(respPayload[len(respPayload)/2:])
	}))
	defer upstream.Close()

	speedLineRe := regexp.MustCompile(`\| 64\.00KB\[CS:([^,]+),US:([^,]+),UR:([^,]+),CR:([^\]]+)\] \|`)

	for _, tc := range []struct {
		name string
		wrap func(c *gin.Context, client *http.Client) *http.Client
	}{
		{name: "WithUpstreamCapture", wrap: service.WithUpstreamCapture},
		{name: "WithUpstreamTransferMetrics", wrap: service.WithUpstreamTransferMetrics},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			gin.DefaultWriter = &output
			router := gin.New()
			SetUpLogger(router)
			router.Use(DecompressRequestMiddleware())
			router.Use(BodyStorageCleanup())
			relayGroup := router.Group("/v1")
			relayGroup.Use(RouteTag(RouteTagRelay))
			relayGroup.POST("/relay", func(c *gin.Context) {
				bs, err := common.GetBodyStorage(c)
				require.NoError(t, err)
				reader, err := bs.NewReader()
				require.NoError(t, err)
				defer reader.Close()
				upBodyData, err := io.ReadAll(reader)
				require.NoError(t, err)

				req, err := http.NewRequestWithContext(c.Request.Context(), http.MethodPost, upstream.URL, newTwoChunkTickReader(upBodyData, waitTick))
				require.NoError(t, err)
				req.ContentLength = int64(len(upBodyData))

				client := tc.wrap(c, upstream.Client())
				upResp, err := client.Do(req)
				require.NoError(t, err)
				defer upResp.Body.Close()

				// 确认 transferResponseWriter 保留底层 Unwrap 链。
				_, canUnwrap := c.Writer.(interface{ Unwrap() http.ResponseWriter })
				require.True(t, canUnwrap)

				data, err := io.ReadAll(upResp.Body)
				require.NoError(t, err)
				c.Status(http.StatusOK)
				_, err = c.Writer.Write(data[:len(data)/2])
				require.NoError(t, err)
				c.Writer.Flush()
				waitTick()
				_, err = c.Writer.WriteString(string(data[len(data)/2:]))
				require.NoError(t, err)
			})

			gateway := httptest.NewServer(router)
			defer gateway.Close()

			req, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/relay", newTwoChunkTickReader(payload, waitTick))
			require.NoError(t, err)
			req.ContentLength = int64(len(payload))
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := gateway.Client().Do(req)
			require.NoError(t, err)
			got, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.Equal(t, respPayload, got)

			logLine := output.String()
			matches := speedLineRe.FindStringSubmatch(logLine)
			require.Len(t, matches, 5, "unexpected log line: %s", logLine)
			for i, label := range []string{"CS", "US", "UR", "CR"} {
				assert.NotEqual(t, "-", matches[i+1], "%s should be measured in %s", label, logLine)
				assert.True(t, strings.HasSuffix(matches[i+1], "/s"), "%s should have /s unit: %s", label, matches[i+1])
			}
		})
	}

	t.Run("非 relay 请求不挂载测速器且保持原日志格式", func(t *testing.T) {
		var output bytes.Buffer
		gin.DefaultWriter = &output
		router := gin.New()
		SetUpLogger(router)
		apiGroup := router.Group("/api")
		apiGroup.Use(RouteTag("api"))
		apiGroup.POST("/status", func(c *gin.Context) {
			assert.Nil(t, common.GetTransferMetrics(c))
			c.String(http.StatusOK, "ok")
		})
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/status", bytes.NewReader([]byte("hello")))
		router.ServeHTTP(resp, req)

		require.Equal(t, http.StatusOK, resp.Code)
		assert.Contains(t, output.String(), "|        5B |")
		assert.NotContains(t, output.String(), "[CS:")
	})
}

type twoChunkTickReader struct {
	first    []byte
	second   []byte
	waitTick func()
	waited   bool
}

func newTwoChunkTickReader(data []byte, waitTick func()) *twoChunkTickReader {
	mid := len(data) / 2
	return &twoChunkTickReader{
		first:    data[:mid],
		second:   data[mid:],
		waitTick: waitTick,
	}
}

func (r *twoChunkTickReader) Read(p []byte) (int, error) {
	if len(r.first) > 0 {
		n := copy(p, r.first)
		r.first = r.first[n:]
		return n, nil
	}
	if !r.waited {
		r.waitTick()
		r.waited = true
	}
	if len(r.second) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.second)
	r.second = r.second[n:]
	if len(r.second) == 0 {
		return n, io.EOF
	}
	return n, nil
}

func TestLocalDebugCapturePreservesClientSendMetrics(t *testing.T) {
	t.Setenv("LOCAL_DEBUG", "1")
	previousMode, previousWriter := gin.Mode(), gin.DefaultWriter
	gin.SetMode(gin.TestMode)
	t.Cleanup(func() {
		gin.SetMode(previousMode)
		gin.DefaultWriter = previousWriter
	})

	payload := bytes.Repeat([]byte("d"), 64<<10)
	waitTick := func() {
		start := time.Now()
		for !time.Now().After(start) {
			runtime.Gosched()
		}
	}

	t.Run("relay 路由复用 LocalDebugCapture 采集的真实 CS", func(t *testing.T) {
		var output bytes.Buffer
		gin.DefaultWriter = &output
		router := gin.New()
		SetUpLogger(router)
		router.Use(LocalDebugCapture())
		router.Use(DecompressRequestMiddleware())
		router.Use(BodyStorageCleanup())
		relayGroup := router.Group("/v1")
		relayGroup.Use(RouteTag(RouteTagRelay))
		relayGroup.POST("/chat/completions", func(c *gin.Context) {
			metrics := common.GetTransferMetrics(c)
			require.NotNil(t, metrics)
			// 此时 handler 还未读取 body，但 CS 字节数已由 LocalDebugCapture 从真实请求体统计完成。
			assert.Equal(t, int64(len(payload)), metrics.ClientSendBytes())
			speed, ok := metrics.ClientSendSpeed()
			assert.True(t, ok)
			assert.Greater(t, speed, 0.0)
			c.Status(http.StatusOK)
			_, _ = c.Writer.Write([]byte("ok"))
		})

		gateway := httptest.NewServer(router)
		defer gateway.Close()

		req, err := http.NewRequest(http.MethodPost, gateway.URL+"/v1/chat/completions", newTwoChunkTickReader(payload, waitTick))
		require.NoError(t, err)
		req.ContentLength = int64(len(payload))
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := gateway.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusOK, resp.StatusCode)

		speedLineRe := regexp.MustCompile(`\| 64\.00KB\[CS:([^,]+),US:([^,]+),UR:([^,]+),CR:([^\]]+)\] \|`)
		matches := speedLineRe.FindStringSubmatch(output.String())
		require.Len(t, matches, 5, "unexpected log line: %s", output.String())
		assert.NotEqual(t, "-", matches[1])
		assert.True(t, strings.HasSuffix(matches[1], "/s"))
	})

	t.Run("api 路由在 LOCAL_DEBUG=1 下仍不挂载测速器", func(t *testing.T) {
		var output bytes.Buffer
		gin.DefaultWriter = &output
		router := gin.New()
		SetUpLogger(router)
		router.Use(LocalDebugCapture())
		apiGroup := router.Group("/api")
		apiGroup.Use(RouteTag("api"))
		apiGroup.POST("/status", func(c *gin.Context) {
			assert.Nil(t, common.GetTransferMetrics(c))
			c.String(http.StatusOK, "ok")
		})

		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/status", bytes.NewReader(payload))
		router.ServeHTTP(resp, req)

		require.Equal(t, http.StatusOK, resp.Code)
		assert.NotContains(t, output.String(), "[CS:")
	})
}
