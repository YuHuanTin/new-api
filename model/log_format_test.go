package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFormatUserLogsStripsQuotaSaturation verifies the admin-only quota
// saturation marker (nested under other.admin_info) is removed for non-admin
// log views, since formatUserLogs strips the whole admin_info object.
func TestFormatUserLogsStripsQuotaSaturation(t *testing.T) {
	other := common.MapToJsonStr(map[string]any{
		"model_price": 0.004,
		"admin_info": map[string]any{
			"quota_saturation": map[string]any{
				"op":      "QuotaFromDecimal",
				"kind":    "overflow",
				"clamped": common.MaxQuota,
			},
		},
	})
	logs := []*Log{{Other: other}}

	formatUserLogs(logs, 0)

	parsed, err := common.StrToMap(logs[0].Other)
	require.NoError(t, err)
	_, hasAdminInfo := parsed["admin_info"]
	require.False(t, hasAdminInfo, "admin_info (and nested quota_saturation) must be stripped for non-admin views")
	// Non-admin billing fields remain visible.
	require.Contains(t, parsed, "model_price")
}

func TestUserConsumeLogHidesStoredStreamConnectionErrors(t *testing.T) {
	const rawOther = `{"stream_status":{"status":"error","end_reason":"scanner_error","end_error":"read tcp backend.test:8080: i/o timeout","errors":["dial tcp backend.test:8080: i/o timeout","Overloaded"]},"root_info":{"raw_error":"dial tcp 10.0.0.5:8080: connection refused (status code: 502)"}}`

	userLogs := []*Log{{Type: LogTypeConsume, Other: rawOther}}
	formatUserLogs(userLogs, 0)
	assert.JSONEq(t, `{"stream_status":{"status":"error","end_reason":"scanner_error","end_error":"Network connection failed or server not responding","errors":["Network connection failed or server not responding","Overloaded"]}}`, userLogs[0].Other)

	adminLogs := []*Log{{Type: LogTypeError, Content: "dial tcp 10.0.0.5:8080: connection refused", Other: rawOther}}
	FormatAdminLogs(adminLogs)
	assert.Equal(t, "Network connection failed or server not responding", adminLogs[0].Content)
	assert.NotContains(t, adminLogs[0].Other, "raw_error")
	assert.NotContains(t, adminLogs[0].Other, "backend.test:8080")
	assert.JSONEq(t, `{"stream_status":{"status":"error","end_reason":"scanner_error","end_error":"Network connection failed or server not responding","errors":["Network connection failed or server not responding","Overloaded"]}}`, adminLogs[0].Other)

	rootLogs := []*Log{{Type: LogTypeError, Content: "status_code=502, Network connection failed or server not responding", Other: rawOther}}
	FormatRootLogs(rootLogs)
	assert.Equal(t, "dial tcp 10.0.0.5:8080: connection refused (status code: 502)", rootLogs[0].Content)
	assert.Contains(t, rootLogs[0].Other, "read tcp backend.test:8080: i/o timeout")
	assert.Contains(t, rootLogs[0].Other, "dial tcp backend.test:8080: i/o timeout")
}

// TestLogFormatDerivesNormalizedInputTotal 验证派生只读已有字段、不写库，
// 且剥离 admin_info 后普通用户仍能拿到总输入。
func TestLogFormatDerivesNormalizedInputTotal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		other  string
		prompt int
		want   float64
	}{
		{
			name:   "openai billing path under a claude request format",
			other:  `{"claude":true,"cache_tokens":178304,"admin_info":{"usage_billing_path":"billing-usage-openai"}}`,
			prompt: 179788,
			want:   179788,
		},
		{
			name:   "anthropic billing path adds cache reads and writes",
			other:  `{"cache_tokens":46137,"cache_creation_tokens":3736,"admin_info":{"usage_billing_path":"billing-usage-anthropic"}}`,
			prompt: 2,
			want:   49875,
		},
		{
			name:   "tiered billing length wins over the request-format heuristic",
			other:  `{"claude":true,"cache_tokens":178304,"billing_tokens":{"len":179788,"p":1484}}`,
			prompt: 179788,
			want:   179788,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := []*Log{{PromptTokens: tc.prompt, Other: tc.other}}

			formatUserLogs(logs, 0)

			parsed, err := common.StrToMap(logs[0].Other)
			require.NoError(t, err)
			assert.NotContains(t, parsed, "admin_info")
			assert.Equal(t, tc.want, parsed["input_tokens_total"])
		})
	}
}

func TestTaskPluginLogVisibilityIsRoleSeparated(t *testing.T) {
	other := common.MapToJsonStr(map[string]any{
		"model_price": 1.25,
		"admin_info": map[string]any{
			"task_plugin": map[string]any{
				"key":     "document-parser",
				"name":    "Document Parser",
				"version": "1.2.3",
			},
		},
		"root_info": map[string]any{
			"upstream_task_id": "upstream-private",
			"task_plugin": map[string]any{
				"generation": 42,
			},
		},
	})

	t.Run("user", func(t *testing.T) {
		logs := []*Log{{Other: other}}
		formatUserLogs(logs, 0)

		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.NotContains(t, parsed, "admin_info")
		assert.NotContains(t, parsed, "root_info")
		assert.Equal(t, 1.25, parsed["model_price"])
	})

	t.Run("admin", func(t *testing.T) {
		logs := []*Log{{Other: other}}
		FormatAdminLogs(logs)

		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.Contains(t, parsed, "admin_info")
		assert.NotContains(t, parsed, "root_info")
	})

	t.Run("root", func(t *testing.T) {
		logs := []*Log{{Other: other}}
		FormatRootLogs(logs)

		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.Contains(t, parsed, "admin_info")
		assert.Contains(t, parsed, "root_info")
	})
}

func TestLegacyLogOtherVisibilityIsRoleSeparated(t *testing.T) {
	other := common.MapToJsonStr(map[string]any{
		"request_path":  "/v1/chat/completions",
		"channel_id":    202,
		"channel_name":  "legacy-secret-channel",
		"channel_type":  1,
		"reject_reason": "legacy-policy-rejection",
		"admin_info": map[string]any{
			"existing_admin_field": "preserved",
		},
		"root_info": map[string]any{
			"upstream_request_id": "upstream-private",
		},
		"audit_info": map[string]any{
			"method": "POST",
		},
	})

	t.Run("user", func(t *testing.T) {
		logs := []*Log{{
			Id:          99,
			ChannelId:   77,
			ChannelName: "resolved-secret-channel",
			Other:       other,
		}}

		formatUserLogs(logs, 10)

		assert.Equal(t, 11, logs[0].Id)
		assert.Equal(t, 77, logs[0].ChannelId)
		assert.Empty(t, logs[0].ChannelName)
		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.Equal(t, "/v1/chat/completions", parsed["request_path"])
		for _, key := range []string{
			"channel_id",
			"channel_name",
			"channel_type",
			"reject_reason",
			"admin_info",
			"root_info",
			"audit_info",
		} {
			assert.NotContains(t, parsed, key)
		}
	})

	t.Run("admin", func(t *testing.T) {
		logs := []*Log{{Other: other}}

		FormatAdminLogs(logs)

		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.Equal(t, "legacy-secret-channel", parsed["channel_name"])
		assert.NotContains(t, parsed, "reject_reason")
		assert.NotContains(t, parsed, "root_info")
		assert.Contains(t, parsed, "audit_info")
		adminInfo, ok := parsed["admin_info"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "preserved", adminInfo["existing_admin_field"])
		assert.Equal(t, "legacy-policy-rejection", adminInfo["reject_reason"])
	})

	t.Run("root", func(t *testing.T) {
		logs := []*Log{{Other: other}}

		FormatRootLogs(logs)

		parsed, err := common.StrToMap(logs[0].Other)
		require.NoError(t, err)
		assert.Equal(t, "legacy-secret-channel", parsed["channel_name"])
		assert.NotContains(t, parsed, "reject_reason")
		assert.Contains(t, parsed, "root_info")
		assert.Contains(t, parsed, "audit_info")
		adminInfo, ok := parsed["admin_info"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "preserved", adminInfo["existing_admin_field"])
		assert.Equal(t, "legacy-policy-rejection", adminInfo["reject_reason"])
	})
}

func TestLegacyRejectReasonDoesNotOverrideScopedValue(t *testing.T) {
	other := common.MapToJsonStr(map[string]any{
		"reject_reason": "legacy-value",
		"admin_info": map[string]any{
			"reject_reason": "scoped-value",
		},
	})
	logs := []*Log{{Other: other}}

	FormatRootLogs(logs)

	parsed, err := common.StrToMap(logs[0].Other)
	require.NoError(t, err)
	assert.NotContains(t, parsed, "reject_reason")
	adminInfo, ok := parsed["admin_info"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "scoped-value", adminInfo["reject_reason"])
}

func TestLegacyRejectReasonHandlesNullAdminInfo(t *testing.T) {
	logs := []*Log{{Other: `{"reject_reason":"legacy-value","admin_info":null}`}}

	FormatAdminLogs(logs)

	parsed, err := common.StrToMap(logs[0].Other)
	require.NoError(t, err)
	assert.NotContains(t, parsed, "reject_reason")
	adminInfo, ok := parsed["admin_info"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "legacy-value", adminInfo["reject_reason"])
}

func TestLogFormattingPreservesLargeIntegerLexemes(t *testing.T) {
	const other = `{"public_id":9007199254740993,"admin_info":{"admin_id":9007199254740995},"root_info":{"generation":18446744073709551615}}`

	t.Run("user", func(t *testing.T) {
		logs := []*Log{{Other: other}}

		formatUserLogs(logs, 0)

		assert.Contains(t, logs[0].Other, `"public_id":9007199254740993`)
		assert.NotContains(t, logs[0].Other, "admin_id")
		assert.NotContains(t, logs[0].Other, "generation")
	})

	t.Run("admin", func(t *testing.T) {
		logs := []*Log{{Other: other}}

		FormatAdminLogs(logs)

		assert.Contains(t, logs[0].Other, `"public_id":9007199254740993`)
		assert.Contains(t, logs[0].Other, `"admin_id":9007199254740995`)
		assert.NotContains(t, logs[0].Other, "generation")
	})

	t.Run("root", func(t *testing.T) {
		logs := []*Log{{Other: other}}

		FormatRootLogs(logs)

		assert.Equal(t, other, logs[0].Other)
	})

	t.Run("unprivileged", func(t *testing.T) {
		const unprivileged = `{"public_id":9007199254740993,"model_price":0.004}`

		userLogs := []*Log{{Other: unprivileged}}
		formatUserLogs(userLogs, 0)
		assert.Equal(t, unprivileged, userLogs[0].Other)

		adminLogs := []*Log{{Other: unprivileged}}
		FormatAdminLogs(adminLogs)
		assert.Equal(t, unprivileged, adminLogs[0].Other)
	})
}

func TestAnomalyCaptureIsRootOnly(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		var capture any = map[string]any{"request_headers": map[string]any{"Authorization": []string{"Bearer secret"}}}
		if compressed {
			capture = common.CompressText(common.MapToJsonStr(capture.(map[string]any)))
		}
		other := common.MapToJsonStr(map[string]any{"admin_info": map[string]any{"anomaly": capture, "anomaly_captured": true, "note": "operational"}})
		admin := []*Log{{Other: other}}
		FormatAdminLogs(admin)
		assert.NotContains(t, admin[0].Other, "anomaly")
		assert.NotContains(t, admin[0].Other, "secret")
		assert.Contains(t, admin[0].Other, "operational")
		user := []*Log{{Other: other}}
		formatUserLogs(user, 0)
		assert.NotContains(t, user[0].Other, "admin_info")
		root := []*Log{{Other: other}}
		FormatRootLogs(root)
		assert.Equal(t, other, root[0].Other, "root formatting must retain the stored representation")
	}
}
