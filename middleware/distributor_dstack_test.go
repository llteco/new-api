package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupDstackDistributorTest(t *testing.T) {
	t.Helper()
	setupDistributorFallbackDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(
		&model.DstackModel{},
		&model.DstackRun{},
		&model.DstackGrant{},
		&model.DstackEventLog{},
		&model.DstackSlotRevision{},
	))
	for _, table := range []string{
		"dstack_grants",
		"dstack_runs",
		"dstack_models",
		"dstack_event_logs",
		"dstack_slot_revisions",
	} {
		require.NoError(t, model.DB.Exec("DELETE FROM "+table).Error)
	}
	originalErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = originalErrorLog })
}

func setDstackGateModeForTest(t *testing.T, mode string) {
	t.Helper()
	old, had := os.LookupEnv("DSTACK_GATE_MODE")
	require.NoError(t, os.Setenv("DSTACK_GATE_MODE", mode))
	model.InitDstackConfig()
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv("DSTACK_GATE_MODE", old))
		} else {
			require.NoError(t, os.Unsetenv("DSTACK_GATE_MODE"))
		}
		model.InitDstackConfig()
	})
}

func seedDstackChannelAndGrant(t *testing.T, email string) *model.Channel {
	t.Helper()
	now := common.GetTimestamp()
	_, err := model.ApplyDstackEvents([]model.DstackEvent{
		{
			EventId:  "run-gate-online",
			Type:     model.DstackEventRunOnline,
			Revision: 1,
			Run: &model.DstackRunEvent{
				RunName:   "gate-run",
				Model:     "dstack-gate-model",
				Endpoint:  "http://gate-run-http.dstack.svc.cluster.local:8000",
				ApiKey:    "sk-gate",
				ExpiresAt: now + 3600,
			},
		},
		{
			EventId:   "grant-gate-" + email,
			Type:      model.DstackEventGrant,
			Revision:  1,
			RunName:   "gate-run",
			Model:     "dstack-gate-model",
			Email:     email,
			SlotId:    901,
			ExpiresAt: now + 3600,
		},
	})
	require.NoError(t, err)
	var channel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "dstack-gate-run").First(&channel).Error)
	return &channel
}

func newDistributeContext(email string, role int, body string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 1)
	common.SetContextKey(c, constant.ContextKeyUserEmail, email)
	common.SetContextKey(c, constant.ContextKeyUserRole, role)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, "default")
	return c
}

// TestDistributeDstackGate 验证预约用户只能命中自己的 run，且无授权用户 403。
func TestDistributeDstackGate(t *testing.T) {
	setupDstackDistributorTest(t)
	setDstackGateModeForTest(t, "enforce")
	dstackChannel := seedDstackChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	// 同名公共渠道优先级更高；若没有 run 绑定，会被优先选中。
	highPriority := int64(100)
	publicChannel := &model.Channel{
		Name:     "public-same-model",
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-public",
		Status:   common.ChannelStatusEnabled,
		Models:   "dstack-gate-model",
		Group:    "default",
		Priority: &highPriority,
	}
	require.NoError(t, model.DB.Create(publicChannel).Error)
	require.NoError(t, publicChannel.AddAbilities(nil))
	model.InitChannelCache()

	alice := newDistributeContext("alice@example.com", common.RoleCommonUser, `{"model":"dstack-gate-model"}`)
	Distribute()(alice)
	assert.Equal(t, http.StatusOK, alice.Writer.Status())
	assert.Equal(t, dstackChannel.Id, alice.GetInt("channel_id"))

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"dstack-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusForbidden, bob.Writer.Status())

	admin := newDistributeContext("bob@example.com", common.RoleAdminUser, `{"model":"dstack-gate-model"}`)
	Distribute()(admin)
	assert.Equal(t, http.StatusOK, admin.Writer.Status())
}

func TestDistributeDstackGateShadowModeDoesNotBlock(t *testing.T) {
	setupDstackDistributorTest(t)
	setDstackGateModeForTest(t, "shadow")
	dstackChannel := seedDstackChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"dstack-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusOK, bob.Writer.Status())
	assert.NotEqual(t, 0, bob.GetInt("channel_id"))
	assert.Equal(t, dstackChannel.Id, bob.GetInt("channel_id"))
}

func TestDistributeDstackGateOffModeDoesNotBlock(t *testing.T) {
	setupDstackDistributorTest(t)
	setDstackGateModeForTest(t, "off")
	seedDstackChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"dstack-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusOK, bob.Writer.Status())
}
