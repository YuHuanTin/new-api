package controller

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServiceOutagesHideConnectionDetails(t *testing.T) {
	require.NoError(t, i18n.Init())
	server := httptest.NewServer(nil)
	server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	host, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	const public = "Network connection failed or server not responding"
	cache := redis.NewClient(&redis.Options{Addr: address, MaxRetries: -1})
	t.Cleanup(func() { _ = cache.Close() })
	cacheErr := cache.Ping(t.Context()).Err()
	require.ErrorContains(t, cacheErr, address)

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousRedis := common.RedisEnabled
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.RedisEnabled = previousRedis
		common.SetDatabaseTypes(previousMain, previousLog)
	})
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeOllama, BaseURL: &server.URL}).Error)
	configureEmailDelivery(t, map[string]string{"EmailProvider": "smtp"})
	oldPort, oldWeChat, oldAddress := common.SMTPPort, common.WeChatAuthEnabled, common.WeChatServerAddress
	t.Cleanup(func() {
		common.SMTPPort, common.WeChatAuthEnabled, common.WeChatServerAddress = oldPort, oldWeChat, oldAddress
	})
	common.SMTPFrom, common.SMTPServer = "sender@example.org", host
	common.SMTPPort, err = strconv.Atoi(port)
	require.NoError(t, err)
	common.WeChatAuthEnabled, common.WeChatServerAddress = true, server.URL

	// All HTTP services go to the closed local port, including Turnstile's
	// fixed Cloudflare URL. No verification code leaves the test process.
	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	http.DefaultTransport = emailHTTPTransport(func(req *http.Request) (*http.Response, error) {
		return nil, cacheErr
	})
	oldTurnstile, oldSecret := common.TurnstileCheckEnabled, common.TurnstileSecretKey
	oldRegister, oldPasswordRegister, oldVerification := common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled
	common.TurnstileCheckEnabled, common.TurnstileSecretKey = true, "test-secret"
	common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled = true, true, true
	t.Cleanup(func() {
		common.TurnstileCheckEnabled, common.TurnstileSecretKey = oldTurnstile, oldSecret
		common.RegisterEnabled, common.PasswordRegisterEnabled, common.EmailVerificationEnabled = oldRegister, oldPasswordRegister, oldVerification
	})

	for _, tc := range []struct {
		name, path, body, want string
		handler                gin.HandlerFunc
	}{
		{"cache", "/cache", "", public, func(c *gin.Context) { common.ApiError(c, fmt.Errorf("cache lookup: %w", cacheErr)) }},
		{"payment", "/payment", "", public, func(c *gin.Context) { paymentError(c, cacheErr) }},
		{"message parameters", "/error", "", public, func(c *gin.Context) {
			common.ApiErrorT(c, "Failed to fetch models: {{error}}", map[string]any{"error": cacheErr.Error()})
		}},
		{"SMTP", "/api/verification?email=reader@example.org", "", `"success":true`, SendEmailVerification},
		{"WeChat", "/api/oauth/wechat?code=private-test-code", "", public, WeChatAuth},
		{"Turnstile", "/api/verification?turnstile=private-test-code", "", "Turnstile verification failed", middleware.TurnstileCheck()},
		{"OIDC", "/api/custom-oauth-provider/discovery", fmt.Sprintf(`{"well_known_url":%q}`, server.URL+"/private-test-code"), "Unable to connect to OIDC server", FetchCustomOAuthDiscovery},
		{"Ollama stream", "/api/channel/ollama/pull/stream", `{"channel_id":1,"model_name":"demo"}`, public, OllamaPullModelStream},
		{"ratio sync", "/api/ratio_sync/fetch", fmt.Sprintf(`{"upstreams":[{"name":"local","base_url":%q}],"timeout":1}`, server.URL), public, FetchUpstreamRatios},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			method := http.MethodGet
			if tc.body != "" {
				method = http.MethodPost
			}
			c.Request = httptest.NewRequest(method, tc.path, strings.NewReader(tc.body))
			c.Request.Header.Set("Content-Type", "application/json")
			tc.handler(c)
			if tc.name == "SMTP" {
				require.NoError(t, WaitForAccountEmails(t.Context()))
				assert.JSONEq(t, `{"success":true,"message":""}`, rec.Body.String())
			}
			body := rec.Body.String()
			assert.Contains(t, body, tc.want)
			assert.NotContains(t, body, host)
			assert.NotContains(t, body, port)
			assert.NotContains(t, body, "private-test-code")
			if tc.name == "Turnstile" {
				assert.True(t, c.IsAborted())
			}
		})
	}
}

func TestStoredFailureHidesEndpointsInEveryRepresentation(t *testing.T) {
	const private = "dial tcp [fd00::7]:16379: i/o timeout"
	const public = "Network connection failed or server not responding"
	task := &model.Task{Status: model.TaskStatusFailure, FailReason: private}
	task.SetData(map[string]any{"error": map[string]any{"message": private}})
	projected := relay.TaskModel2Dto(task)
	assert.Equal(t, public, projected.FailReason)
	assert.Empty(t, projected.ResultURL)
	task.PrivateData.ResultURL = private
	assert.Empty(t, task.GetResultURL())
	assert.JSONEq(t, `{"error":{"message":"Network connection failed or server not responding"}}`, string(projected.Data))
	assert.Equal(t, private, task.FailReason)
	encoded := ` {"balance_detail":{"keys":{"0":{"error":"dial tcp \u0031\u0030.0.0.1:6379: i/o timeout"}}},"base_url":"http://10.0.0.1:6379","id":9007199254740993}`
	expected := ` {"balance_detail":{"keys":{"0":{"error":"Network connection failed or server not responding"}}},"base_url":"http://10.0.0.1:6379","id":9007199254740993}`
	assert.Equal(t, expected, common.PublicErrorFieldsJSON(encoded))
	assert.JSONEq(t, `{"error":{"message":"Network connection failed or server not responding","address":null,"port":null},"status":502}`,
		common.PublicErrorFieldsJSON(`{"error":{"message":"getaddrinfo ENOTFOUND redis.internal","address":"redis.internal","port":6379},"status":502}`))
	provider := types.WithOpenAIError(types.OpenAIError{Message: "Service unavailable", Code: "unavailable", Metadata: []byte(`{"cause":{"host":"redis.internal","port":6379}}`)}, http.StatusBadGateway)
	apiError := provider.ToOpenAIError()
	assert.Equal(t, public, apiError.Message)
	assert.Empty(t, apiError.Metadata)
	assert.Equal(t, public, provider.ToClaudeError().Message)
	domainErr := errors.New("model not found")
	assert.Same(t, domainErr, common.PublicError(domainErr))
}

func TestRootViewerReceivesDiagnosticDetailsWhileNonRootRedacts(t *testing.T) {
	require.NoError(t, i18n.Init())
	const public = "Network connection failed or server not responding"
	server := httptest.NewServer(nil)
	server.Close()
	address := strings.TrimPrefix(server.URL, "http://")
	host, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	cache := redis.NewClient(&redis.Options{Addr: address, MaxRetries: -1})
	t.Cleanup(func() { _ = cache.Close() })
	cacheErr := cache.Ping(t.Context()).Err()
	require.ErrorContains(t, cacheErr, address)

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousErrorLog := constant.ErrorLogEnabled
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		constant.ErrorLogEnabled = previousErrorLog
	})
	db := setupModelListControllerTestDB(t)
	model.LOG_DB = db
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	require.NoError(t, db.Create(&model.Channel{Id: 1, Type: constant.ChannelTypeOllama, BaseURL: &server.URL}).Error)
	constant.ErrorLogEnabled = true

	previousTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	http.DefaultTransport = emailHTTPTransport(func(req *http.Request) (*http.Response, error) {
		return nil, cacheErr
	})

	callWithRole := func(role int, method, path, body string, handler gin.HandlerFunc) string {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(method, path, strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		if role > 0 {
			c.Set("role", role)
		}
		handler(c)
		return rec.Body.String()
	}

	for _, tc := range []struct {
		name, method, path, body string
		handler                  gin.HandlerFunc
	}{
		{"ApiError", http.MethodGet, "/cache", "", func(c *gin.Context) { common.ApiError(c, fmt.Errorf("cache lookup: %w", cacheErr)) }},
		{"ApiErrorT", http.MethodGet, "/error", "", func(c *gin.Context) {
			common.ApiErrorT(c, "Failed to fetch models: {{error}}", map[string]any{"error": cacheErr.Error()})
		}},
		{"Ollama stream", http.MethodPost, "/api/channel/ollama/pull/stream", `{"channel_id":1,"model_name":"demo"}`, OllamaPullModelStream},
		{"ratio sync", http.MethodPost, "/api/ratio_sync/fetch", fmt.Sprintf(`{"upstreams":[{"name":"local","base_url":%q}],"timeout":1}`, server.URL), FetchUpstreamRatios},
		{"OIDC", http.MethodPost, "/api/custom-oauth-provider/discovery", fmt.Sprintf(`{"well_known_url":%q}`, server.URL+"/oidc"), FetchCustomOAuthDiscovery},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rootBody := callWithRole(common.RoleRootUser, tc.method, tc.path, tc.body, tc.handler)
			assert.Contains(t, rootBody, address)

			for _, role := range []int{0, common.RoleCommonUser, common.RoleAdminUser} {
				body := callWithRole(role, tc.method, tc.path, tc.body, tc.handler)
				assert.NotContains(t, body, host)
				assert.NotContains(t, body, port)
				if tc.name == "OIDC" {
					assert.Contains(t, body, "Unable to connect to OIDC server")
				} else {
					assert.Contains(t, body, public)
				}
			}
		})
	}

	t.Run("tasksToDto", func(t *testing.T) {
		const private = "dial tcp [fd00::7]:16379: i/o timeout"
		task := &model.Task{Status: model.TaskStatusFailure, FailReason: private}
		task.SetData(map[string]any{"error": map[string]any{"message": private}})

		rootItems := tasksToDto([]*model.Task{task}, false, common.RoleRootUser)
		assert.Equal(t, private, rootItems[0].FailReason)
		assert.Contains(t, string(rootItems[0].Data), private)

		for _, role := range []int{common.RoleCommonUser, common.RoleAdminUser} {
			items := tasksToDto([]*model.Task{task}, false, role)
			assert.Equal(t, public, items[0].FailReason)
			assert.JSONEq(t, `{"error":{"message":"Network connection failed or server not responding"}}`, string(items[0].Data))
		}
	})

	t.Run("SystemTask.ToResponseForViewer", func(t *testing.T) {
		const private = "dial tcp 10.9.8.7:5432: i/o timeout"
		sysTask := &model.SystemTask{
			Status: model.SystemTaskStatusFailed,
			State:  `{"error":"` + private + `"}`,
			Result: `{"last_error":"` + private + `"}`,
			Error:  private,
		}
		rootResp := sysTask.ToResponseForViewer(true)
		assert.Equal(t, private, rootResp.Error)
		assert.Equal(t, private, rootResp.State.(map[string]any)["error"])
		assert.Equal(t, private, rootResp.Result.(map[string]any)["last_error"])

		nonRootResp := sysTask.ToResponseForViewer(false)
		assert.Equal(t, public, nonRootResp.Error)
		assert.Equal(t, public, nonRootResp.State.(map[string]any)["error"])
		assert.Equal(t, public, nonRootResp.Result.(map[string]any)["last_error"])
	})

	t.Run("RecordRelayErrorLog role visibility", func(t *testing.T) {
		const rawErr = `Post "https://10.8.8.8:8443/v1/chat?api_key=super-secret-value": dial tcp 10.8.8.8:8443: connect: connection refused`
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		c.Set("id", 7)
		c.Set("token_name", "tok")
		c.Set("original_model", "gpt-test")
		c.Set("token_id", 1)
		c.Set("group", "default")
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, "https://10.8.8.8:8443")

		apiErr := types.NewErrorWithStatusCode(errors.New(rawErr), types.ErrorCodeDoRequestFailed, http.StatusBadGateway)
		service.RecordRelayErrorLog(c, 1, apiErr, nil)

		var stored model.Log
		require.NoError(t, model.LOG_DB.Where("user_id = ?", 7).First(&stored).Error)
		assert.NotContains(t, stored.Content, "super-secret-value")
		assert.NotContains(t, stored.Content, "10.8.8.8:8443")

		rootCopy := []*model.Log{{Type: stored.Type, Content: stored.Content, Other: stored.Other}}
		model.FormatRootLogs(rootCopy)
		assert.Contains(t, rootCopy[0].Content, "10.8.8.8:8443")
		assert.Contains(t, rootCopy[0].Content, "api_key=***")
		assert.NotContains(t, rootCopy[0].Content, "super-secret-value")

		adminCopy := []*model.Log{{Type: stored.Type, Content: stored.Content, Other: stored.Other}}
		model.FormatAdminLogs(adminCopy)
		assert.Contains(t, adminCopy[0].Content, public)
		assert.NotContains(t, adminCopy[0].Content, "10.8.8.8")
		assert.NotContains(t, adminCopy[0].Content, "super-secret-value")
		assert.NotContains(t, adminCopy[0].Other, "raw_error")

		userLogs, total, err := model.GetUserLogs(7, model.LogFilter{Type: model.LogTypeError}, 0, 10)
		require.NoError(t, err)
		require.Equal(t, int64(1), total)
		assert.Contains(t, userLogs[0].Content, public)
		assert.NotContains(t, userLogs[0].Content, "10.8.8.8")
		assert.NotContains(t, userLogs[0].Content, "super-secret-value")
		assert.NotContains(t, userLogs[0].Other, "root_info")
	})
}
