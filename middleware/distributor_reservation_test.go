package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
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

func setupReservationDistributorTest(t *testing.T) {
	t.Helper()
	setupDistributorFallbackDB(t)
	require.NoError(t, i18n.Init())
	require.NoError(t, model.DB.AutoMigrate(
		&model.ReservationModel{},
		&model.ReservationInstance{},
		&model.ReservationGrant{},
		&model.ReservationEventLog{},
		&model.ReservationRevision{},
	))
	for _, table := range []string{
		"reservation_grants",
		"reservation_instances",
		"reservation_models",
		"reservation_event_logs",
		"reservation_revisions",
	} {
		require.NoError(t, model.DB.Exec("DELETE FROM "+table).Error)
	}
	originalErrorLog := constant.ErrorLogEnabled
	constant.ErrorLogEnabled = false
	t.Cleanup(func() { constant.ErrorLogEnabled = originalErrorLog })
}

func setReservationGateModeForTest(t *testing.T, mode string) {
	t.Helper()
	old, had := os.LookupEnv("MODEL_RESERVATION_GATE_MODE")
	require.NoError(t, os.Setenv("MODEL_RESERVATION_GATE_MODE", mode))
	model.InitReservationConfig()
	t.Cleanup(func() {
		if had {
			require.NoError(t, os.Setenv("MODEL_RESERVATION_GATE_MODE", old))
		} else {
			require.NoError(t, os.Unsetenv("MODEL_RESERVATION_GATE_MODE"))
		}
		model.InitReservationConfig()
	})
}

func seedReservationChannelAndGrant(t *testing.T, email string) *model.Channel {
	t.Helper()
	now := common.GetTimestamp()
	_, err := model.ApplyReservationEvents([]model.ReservationEvent{
		{
			EventId:  "instance-gate-online",
			Type:     model.ReservationEventInstanceOnline,
			Revision: 1,
			Instance: &model.ReservationInstanceEvent{
				InstanceId: "gate-inst",
				Model:      "reservation-gate-model",
				Endpoint:   "http://gate-inst-http.reservation.svc.cluster.local:8000",
				ApiKey:     "sk-gate",
				ExpiresAt:  now + 3600,
			},
		},
		{
			EventId:       "grant-gate-" + email,
			Type:          model.ReservationEventGrant,
			Revision:      1,
			InstanceId:    "gate-inst",
			Model:         "reservation-gate-model",
			Email:         email,
			ReservationId: 901,
			ExpiresAt:     now + 3600,
		},
	})
	require.NoError(t, err)
	var channel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "reservation-gate-inst").First(&channel).Error)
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

// TestDistributeReservationGate 验证预约用户只能命中自己的实例，且无授权用户 403。
func TestDistributeReservationGate(t *testing.T) {
	setupReservationDistributorTest(t)
	setReservationGateModeForTest(t, "enforce")
	reservationChannel := seedReservationChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	// 同名公共渠道优先级更高；若没有实例绑定，会被优先选中。
	highPriority := int64(100)
	publicChannel := &model.Channel{
		Name:     "public-same-model",
		Type:     constant.ChannelTypeOpenAI,
		Key:      "sk-public",
		Status:   common.ChannelStatusEnabled,
		Models:   "reservation-gate-model",
		Group:    "default",
		Priority: &highPriority,
	}
	require.NoError(t, model.DB.Create(publicChannel).Error)
	require.NoError(t, publicChannel.AddAbilities(nil))
	model.InitChannelCache()

	alice := newDistributeContext("alice@example.com", common.RoleCommonUser, `{"model":"reservation-gate-model"}`)
	Distribute()(alice)
	assert.Equal(t, http.StatusOK, alice.Writer.Status())
	assert.Equal(t, reservationChannel.Id, alice.GetInt("channel_id"))

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"reservation-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusForbidden, bob.Writer.Status())

	admin := newDistributeContext("bob@example.com", common.RoleAdminUser, `{"model":"reservation-gate-model"}`)
	Distribute()(admin)
	assert.Equal(t, http.StatusOK, admin.Writer.Status())
}

func TestDistributeReservationGateShadowModeDoesNotBlock(t *testing.T) {
	setupReservationDistributorTest(t)
	setReservationGateModeForTest(t, "shadow")
	reservationChannel := seedReservationChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"reservation-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusOK, bob.Writer.Status())
	assert.NotEqual(t, 0, bob.GetInt("channel_id"))
	assert.Equal(t, reservationChannel.Id, bob.GetInt("channel_id"))
}

func TestDistributeReservationGateOffModeDoesNotBlock(t *testing.T) {
	setupReservationDistributorTest(t)
	setReservationGateModeForTest(t, "off")
	seedReservationChannelAndGrant(t, "alice@example.com")
	model.InitChannelCache()

	bob := newDistributeContext("bob@example.com", common.RoleCommonUser, `{"model":"reservation-gate-model"}`)
	Distribute()(bob)
	assert.Equal(t, http.StatusOK, bob.Writer.Status())
}

// 令牌指定渠道同样受 grant 约束：授权只允许路由到该 grant 的实例渠道。
func TestDistributeReservationGateRestrictsPinnedChannel(t *testing.T) {
	setupReservationDistributorTest(t)
	setReservationGateModeForTest(t, "enforce")
	seedReservationChannelAndGrant(t, "alice@example.com")

	other := &model.Channel{
		Name:   "other-reservation-model-channel",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "sk-other",
		Status: common.ChannelStatusEnabled,
		Models: "reservation-gate-model",
		Group:  "default",
	}
	require.NoError(t, model.DB.Create(other).Error)
	require.NoError(t, other.AddAbilities(nil))
	model.InitChannelCache()

	alice := newDistributeContext("alice@example.com", common.RoleCommonUser, `{"model":"reservation-gate-model"}`)
	common.SetContextKey(alice, constant.ContextKeyTokenSpecificChannelId, strconv.Itoa(other.Id))
	Distribute()(alice)
	assert.Equal(t, http.StatusForbidden, alice.Writer.Status())
}
