package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupReservationTestDB(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(
		&ReservationModel{},
		&ReservationInstance{},
		&ReservationGrant{},
		&ReservationEventLog{},
		&ReservationRevision{},
	))
	for _, table := range []interface{}{
		&ReservationGrant{},
		&ReservationInstance{},
		&ReservationModel{},
		&ReservationEventLog{},
		&ReservationRevision{},
	} {
		require.NoError(t, DB.Session(&gorm.Session{AllowGlobalUpdate: true}).Unscoped().Delete(table).Error)
	}

	var channelIds []int
	require.NoError(t, DB.Model(&Channel{}).Where("tag = ?", reservationChannelTag).Pluck("id", &channelIds).Error)
	if len(channelIds) > 0 {
		require.NoError(t, DB.Where("channel_id IN ?", channelIds).Delete(&Ability{}).Error)
		require.NoError(t, DB.Where("id IN ?", channelIds).Delete(&Channel{}).Error)
	}

	originalMode, originalBypass := reservationGateMode, reservationBypassAdmin
	t.Cleanup(func() {
		reservationGateMode, reservationBypassAdmin = originalMode, originalBypass
		require.NoError(t, InitReservationCache())
		InitChannelCache()
	})
	reservationGateMode = "enforce"
	reservationBypassAdmin = true
	require.NoError(t, InitReservationCache())
	InitChannelCache()
}

func reservationInstanceOnlineEvent(instanceId, modelName string, revision, expiresAt int64) ReservationEvent {
	return ReservationEvent{
		EventId:  fmt.Sprintf("inst-%s-%d", instanceId, revision),
		Type:     ReservationEventInstanceOnline,
		Revision: revision,
		Instance: &ReservationInstanceEvent{
			InstanceId: instanceId,
			Model:      modelName,
			Endpoint:   "http://" + instanceId + "-http.reservation.svc.cluster.local:8000",
			ApiKey:     "sk-test-" + instanceId,
			ExpiresAt:  expiresAt,
		},
	}
}

func reservationGrantEvent(reservationId int64, email, modelName, instanceId string, revision, expiresAt int64) ReservationEvent {
	return ReservationEvent{
		EventId:       fmt.Sprintf("grant-%s-%s-%d-%d", instanceId, email, reservationId, revision),
		Type:          ReservationEventGrant,
		Revision:      revision,
		InstanceId:    instanceId,
		Model:         modelName,
		Email:         email,
		ReservationId: reservationId,
		ExpiresAt:     expiresAt,
	}
}

func TestReservationInstanceOnlineAndGrantAllowOnlyGrantedUser(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	results, err := ApplyReservationEvents([]ReservationEvent{
		reservationInstanceOnlineEvent("inst-allow", "reservation-allow", 1, expiresAt),
		reservationGrantEvent(101, "Alice@Example.com", "reservation-allow", "inst-allow", 1, expiresAt),
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, ReservationResultApplied, results[0].Status)
	assert.Equal(t, ReservationResultApplied, results[1].Status)

	var channel Channel
	require.NoError(t, DB.Where("name = ?", "reservation-inst-allow").First(&channel).Error)
	assert.Equal(t, "reservation-allow", channel.Models)
	assert.Equal(t, reservationChannelGroup, channel.Group)
	assert.Equal(t, common.ChannelStatusEnabled, channel.Status)
	assert.Equal(t, reservationChannelTag, channel.GetTag())

	hasGrant, allowed := ReservationAccess("alice@example.com", "reservation-allow", now)
	assert.True(t, hasGrant)
	assert.True(t, allowed[channel.Id])

	hasGrant, allowed = ReservationAccess("bob@example.com", "reservation-allow", now)
	assert.False(t, hasGrant)
	assert.Empty(t, allowed)

	filtered := FilterReservationModelsForUser("alice@example.com", common.RoleCommonUser, []string{"reservation-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"reservation-allow", "gpt-4o"}, filtered)
	filtered = FilterReservationModelsForUser("bob@example.com", common.RoleCommonUser, []string{"reservation-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"gpt-4o"}, filtered)
	filtered = FilterReservationModelsForUser("bob@example.com", common.RoleAdminUser, []string{"reservation-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"reservation-allow", "gpt-4o"}, filtered)
}

func TestReservationGrantExpiresWithoutRevoke(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 1

	_, err := ApplyReservationEvents([]ReservationEvent{
		reservationInstanceOnlineEvent("inst-expire", "reservation-expire", 1, expiresAt),
		reservationGrantEvent(201, "alice@example.com", "reservation-expire", "inst-expire", 1, expiresAt),
	})
	require.NoError(t, err)

	hasGrant, _ := ReservationAccess("alice@example.com", "reservation-expire", now)
	assert.True(t, hasGrant)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-expire", now+2)
	assert.False(t, hasGrant)

	// 过期 grant 直接被忽略，不会重新写入。
	results, err := ApplyReservationEvents([]ReservationEvent{
		reservationGrantEvent(202, "alice@example.com", "reservation-expire", "inst-expire", 2, now-1),
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, ReservationResultIgnored, results[0].Status)
}

func TestReservationRevokeAndRevisionOrdering(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	_, err := ApplyReservationEvents([]ReservationEvent{
		reservationInstanceOnlineEvent("inst-rev", "reservation-rev", 1, expiresAt),
		reservationGrantEvent(301, "alice@example.com", "reservation-rev", "inst-rev", 2, expiresAt),
	})
	require.NoError(t, err)
	hasGrant, _ := ReservationAccess("alice@example.com", "reservation-rev", now)
	assert.True(t, hasGrant)

	results, err := ApplyReservationEvents([]ReservationEvent{{
		EventId:       "revoke-301",
		Type:          ReservationEventRevoke,
		Revision:      3,
		ReservationId: 301,
	}})
	require.NoError(t, err)
	assert.Equal(t, ReservationResultApplied, results[0].Status)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-rev", now)
	assert.False(t, hasGrant)

	// 旧 revision 的 grant 不得把授权复活。
	results, err = ApplyReservationEvents([]ReservationEvent{
		reservationGrantEvent(301, "alice@example.com", "reservation-rev", "inst-rev", 1, expiresAt),
	})
	require.NoError(t, err)
	assert.Equal(t, ReservationResultIgnored, results[0].Status)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-rev", now)
	assert.False(t, hasGrant)

	results, err = ApplyReservationEvents([]ReservationEvent{
		reservationGrantEvent(301, "alice@example.com", "reservation-rev", "inst-rev", 4, expiresAt),
	})
	require.NoError(t, err)
	assert.Equal(t, ReservationResultApplied, results[0].Status)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-rev", now)
	assert.True(t, hasGrant)
}

func TestReservationInstanceOfflineDisablesChannelAndStopsRouting(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	_, err := ApplyReservationEvents([]ReservationEvent{
		reservationInstanceOnlineEvent("inst-offline", "reservation-offline", 1, expiresAt),
		reservationGrantEvent(401, "alice@example.com", "reservation-offline", "inst-offline", 1, expiresAt),
	})
	require.NoError(t, err)

	var channel Channel
	require.NoError(t, DB.Where("name = ?", "reservation-inst-offline").First(&channel).Error)
	require.Equal(t, common.ChannelStatusEnabled, channel.Status)

	_, err = ApplyReservationEvents([]ReservationEvent{{
		EventId:    "offline-inst-offline",
		Type:       ReservationEventInstanceOffline,
		Revision:   2,
		InstanceId: "inst-offline",
	}})
	require.NoError(t, err)

	require.NoError(t, DB.First(&channel, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channel.Status)

	hasGrant, allowed := ReservationAccess("alice@example.com", "reservation-offline", now)
	assert.True(t, hasGrant)
	assert.Empty(t, allowed, "offline instance must not leave any routable channel")
}

func TestReservationEventIdempotency(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()
	event := reservationInstanceOnlineEvent("inst-idem", "reservation-idem", 1, now+3600)

	results, err := ApplyReservationEvents([]ReservationEvent{event, event})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, ReservationResultApplied, results[0].Status)
	assert.Equal(t, ReservationResultDuplicate, results[1].Status)
}

func TestGetRandomSatisfiedChannelWithAllowedFiltersCandidates(t *testing.T) {
	originalCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = originalCache })
	setupReservationTestDB(t)

	weight := uint(10)
	first := &Channel{
		Name:   "allowed-first",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "key-first",
		Status: common.ChannelStatusEnabled,
		Models: "allowed-model",
		Group:  "default",
		Weight: &weight,
	}
	require.NoError(t, DB.Create(first).Error)
	require.NoError(t, first.AddAbilities(nil))
	second := &Channel{
		Name:   "allowed-second",
		Type:   constant.ChannelTypeOpenAI,
		Key:    "key-second",
		Status: common.ChannelStatusEnabled,
		Models: "allowed-model",
		Group:  "default",
		Weight: &weight,
	}
	require.NoError(t, DB.Create(second).Error)
	require.NoError(t, second.AddAbilities(nil))
	InitChannelCache()

	for i := 0; i < 30; i++ {
		selected, err := GetRandomSatisfiedChannelWithAllowed("default", "allowed-model", nil, "", map[int]bool{second.Id: true})
		require.NoError(t, err)
		require.NotNil(t, selected)
		assert.Equal(t, second.Id, selected.Id)
	}
	selected, err := GetRandomSatisfiedChannelWithAllowed("default", "allowed-model", nil, "", map[int]bool{})
	require.NoError(t, err)
	assert.Nil(t, selected)

	common.MemoryCacheEnabled = false
	selected, err = GetRandomSatisfiedChannelWithAllowed("default", "allowed-model", nil, "", map[int]bool{first.Id: true})
	require.NoError(t, err)
	require.NotNil(t, selected)
	assert.Equal(t, first.Id, selected.Id)
}

// 非法事件必须逐条 rejected，且不能中断同批后续事件或让调用方重试。
func TestReservationInvalidEventRejectedWithoutStoppingBatch(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()

	results, err := ApplyReservationEvents([]ReservationEvent{
		{
			EventId:  "bad-instance-online",
			Type:     ReservationEventInstanceOnline,
			Revision: 1,
			Instance: &ReservationInstanceEvent{
				InstanceId: "bad-inst",
				Model:      "reservation-bad",
				Endpoint:   "http://bad-inst.reservation.svc.cluster.local:8000",
				// apiKey 缺失，属于事件本身非法。
				ExpiresAt: now + 3600,
			},
		},
		reservationInstanceOnlineEvent("inst-after-bad", "reservation-after-bad", 1, now+3600),
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, ReservationResultRejected, results[0].Status)
	assert.Contains(t, results[0].Error, "apiKey")
	assert.Equal(t, ReservationResultApplied, results[1].Status)
}

// 新 revision 把授权缩短为已过期时，必须清除旧的更长授权并推进 revision。
func TestReservationNewerExpiredGrantRevokesOlderGrant(t *testing.T) {
	setupReservationTestDB(t)
	now := common.GetTimestamp()

	_, err := ApplyReservationEvents([]ReservationEvent{
		reservationInstanceOnlineEvent("inst-shorten", "reservation-shorten", 1, now+3600),
		reservationGrantEvent(501, "alice@example.com", "reservation-shorten", "inst-shorten", 1, now+3600),
	})
	require.NoError(t, err)
	hasGrant, _ := ReservationAccess("alice@example.com", "reservation-shorten", now)
	require.True(t, hasGrant)

	// revision 2 把预约缩短为已过期：旧授权必须被删除。
	results, err := ApplyReservationEvents([]ReservationEvent{
		reservationGrantEvent(501, "alice@example.com", "reservation-shorten", "inst-shorten", 2, now-1),
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, ReservationResultApplied, results[0].Status)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-shorten", now)
	assert.False(t, hasGrant)

	// 延迟到达的旧 revision 不能复活授权。
	delayed := reservationGrantEvent(501, "alice@example.com", "reservation-shorten", "inst-shorten", 1, now+3600)
	delayed.EventId = "grant-shorten-delayed-rev1"
	results, err = ApplyReservationEvents([]ReservationEvent{delayed})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, ReservationResultIgnored, results[0].Status)
	hasGrant, _ = ReservationAccess("alice@example.com", "reservation-shorten", now)
	assert.False(t, hasGrant)
}
