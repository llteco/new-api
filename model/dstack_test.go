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

func setupDstackTestDB(t *testing.T) {
	t.Helper()
	require.NoError(t, DB.AutoMigrate(
		&DstackModel{},
		&DstackRun{},
		&DstackGrant{},
		&DstackEventLog{},
		&DstackSlotRevision{},
	))
	for _, table := range []interface{}{
		&DstackGrant{},
		&DstackRun{},
		&DstackModel{},
		&DstackEventLog{},
		&DstackSlotRevision{},
	} {
		require.NoError(t, DB.Session(&gorm.Session{AllowGlobalUpdate: true}).Unscoped().Delete(table).Error)
	}

	var channelIds []int
	require.NoError(t, DB.Model(&Channel{}).Where("tag = ?", dstackChannelTag).Pluck("id", &channelIds).Error)
	if len(channelIds) > 0 {
		require.NoError(t, DB.Where("channel_id IN ?", channelIds).Delete(&Ability{}).Error)
		require.NoError(t, DB.Where("id IN ?", channelIds).Delete(&Channel{}).Error)
	}

	originalMode, originalBypass := dstackGateMode, dstackBypassAdmin
	t.Cleanup(func() {
		dstackGateMode, dstackBypassAdmin = originalMode, originalBypass
		InitDstackCache()
		InitChannelCache()
	})
	dstackGateMode = "enforce"
	dstackBypassAdmin = true
	InitDstackCache()
	InitChannelCache()
}

func dstackRunOnlineEvent(runName, modelName string, revision, expiresAt int64) DstackEvent {
	return DstackEvent{
		EventId:  fmt.Sprintf("run-%s-%d", runName, revision),
		Type:     DstackEventRunOnline,
		Revision: revision,
		Run: &DstackRunEvent{
			RunName:   runName,
			Model:     modelName,
			Endpoint:  "http://" + runName + "-http.dstack.svc.cluster.local:8000",
			ApiKey:    "sk-test-" + runName,
			ExpiresAt: expiresAt,
		},
	}
}

func dstackGrantEvent(slotId int64, email, modelName, runName string, revision, expiresAt int64) DstackEvent {
	return DstackEvent{
		EventId:   fmt.Sprintf("grant-%s-%s-%d-%d", runName, email, slotId, revision),
		Type:      DstackEventGrant,
		Revision:  revision,
		RunName:   runName,
		Model:     modelName,
		Email:     email,
		SlotId:    slotId,
		ExpiresAt: expiresAt,
	}
}

func TestDstackRunOnlineAndGrantAllowOnlyGrantedUser(t *testing.T) {
	setupDstackTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	results, err := ApplyDstackEvents([]DstackEvent{
		dstackRunOnlineEvent("run-allow", "dstack-allow", 1, expiresAt),
		dstackGrantEvent(101, "Alice@Example.com", "dstack-allow", "run-allow", 1, expiresAt),
	})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, DstackResultApplied, results[0].Status)
	assert.Equal(t, DstackResultApplied, results[1].Status)

	var channel Channel
	require.NoError(t, DB.Where("name = ?", "dstack-run-allow").First(&channel).Error)
	assert.Equal(t, "dstack-allow", channel.Models)
	assert.Equal(t, dstackChannelGroup, channel.Group)
	assert.Equal(t, common.ChannelStatusEnabled, channel.Status)
	assert.Equal(t, dstackChannelTag, channel.GetTag())

	hasGrant, allowed := DstackAccess("alice@example.com", "dstack-allow", now)
	assert.True(t, hasGrant)
	assert.True(t, allowed[channel.Id])

	hasGrant, allowed = DstackAccess("bob@example.com", "dstack-allow", now)
	assert.False(t, hasGrant)
	assert.Empty(t, allowed)

	filtered := FilterDstackModelsForUser("alice@example.com", common.RoleCommonUser, []string{"dstack-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"dstack-allow", "gpt-4o"}, filtered)
	filtered = FilterDstackModelsForUser("bob@example.com", common.RoleCommonUser, []string{"dstack-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"gpt-4o"}, filtered)
	filtered = FilterDstackModelsForUser("bob@example.com", common.RoleAdminUser, []string{"dstack-allow", "gpt-4o"}, now)
	assert.Equal(t, []string{"dstack-allow", "gpt-4o"}, filtered)
}

func TestDstackGrantExpiresWithoutRevoke(t *testing.T) {
	setupDstackTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 1

	_, err := ApplyDstackEvents([]DstackEvent{
		dstackRunOnlineEvent("run-expire", "dstack-expire", 1, expiresAt),
		dstackGrantEvent(201, "alice@example.com", "dstack-expire", "run-expire", 1, expiresAt),
	})
	require.NoError(t, err)

	hasGrant, _ := DstackAccess("alice@example.com", "dstack-expire", now)
	assert.True(t, hasGrant)
	hasGrant, _ = DstackAccess("alice@example.com", "dstack-expire", now+2)
	assert.False(t, hasGrant)

	// 过期 grant 直接被忽略，不会重新写入。
	results, err := ApplyDstackEvents([]DstackEvent{
		dstackGrantEvent(202, "alice@example.com", "dstack-expire", "run-expire", 2, now-1),
	})
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, DstackResultIgnored, results[0].Status)
}

func TestDstackRevokeAndRevisionOrdering(t *testing.T) {
	setupDstackTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	_, err := ApplyDstackEvents([]DstackEvent{
		dstackRunOnlineEvent("run-rev", "dstack-rev", 1, expiresAt),
		dstackGrantEvent(301, "alice@example.com", "dstack-rev", "run-rev", 2, expiresAt),
	})
	require.NoError(t, err)
	hasGrant, _ := DstackAccess("alice@example.com", "dstack-rev", now)
	assert.True(t, hasGrant)

	results, err := ApplyDstackEvents([]DstackEvent{{
		EventId:  "revoke-301",
		Type:     DstackEventRevoke,
		Revision: 3,
		SlotId:   301,
	}})
	require.NoError(t, err)
	assert.Equal(t, DstackResultApplied, results[0].Status)
	hasGrant, _ = DstackAccess("alice@example.com", "dstack-rev", now)
	assert.False(t, hasGrant)

	// 旧 revision 的 grant 不得把授权复活。
	results, err = ApplyDstackEvents([]DstackEvent{
		dstackGrantEvent(301, "alice@example.com", "dstack-rev", "run-rev", 1, expiresAt),
	})
	require.NoError(t, err)
	assert.Equal(t, DstackResultIgnored, results[0].Status)
	hasGrant, _ = DstackAccess("alice@example.com", "dstack-rev", now)
	assert.False(t, hasGrant)

	results, err = ApplyDstackEvents([]DstackEvent{
		dstackGrantEvent(301, "alice@example.com", "dstack-rev", "run-rev", 4, expiresAt),
	})
	require.NoError(t, err)
	assert.Equal(t, DstackResultApplied, results[0].Status)
	hasGrant, _ = DstackAccess("alice@example.com", "dstack-rev", now)
	assert.True(t, hasGrant)
}

func TestDstackRunOfflineDisablesChannelAndStopsRouting(t *testing.T) {
	setupDstackTestDB(t)
	now := common.GetTimestamp()
	expiresAt := now + 3600

	_, err := ApplyDstackEvents([]DstackEvent{
		dstackRunOnlineEvent("run-offline", "dstack-offline", 1, expiresAt),
		dstackGrantEvent(401, "alice@example.com", "dstack-offline", "run-offline", 1, expiresAt),
	})
	require.NoError(t, err)

	var channel Channel
	require.NoError(t, DB.Where("name = ?", "dstack-run-offline").First(&channel).Error)
	require.Equal(t, common.ChannelStatusEnabled, channel.Status)

	_, err = ApplyDstackEvents([]DstackEvent{{
		EventId:  "offline-run-offline",
		Type:     DstackEventRunOffline,
		Revision: 2,
		RunName:  "run-offline",
	}})
	require.NoError(t, err)

	require.NoError(t, DB.First(&channel, channel.Id).Error)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, channel.Status)

	hasGrant, allowed := DstackAccess("alice@example.com", "dstack-offline", now)
	assert.True(t, hasGrant)
	assert.Empty(t, allowed, "offline run must not leave any routable channel")
}

func TestDstackEventIdempotency(t *testing.T) {
	setupDstackTestDB(t)
	now := common.GetTimestamp()
	event := dstackRunOnlineEvent("run-idem", "dstack-idem", 1, now+3600)

	results, err := ApplyDstackEvents([]DstackEvent{event, event})
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, DstackResultApplied, results[0].Status)
	assert.Equal(t, DstackResultDuplicate, results[1].Status)
}

func TestGetRandomSatisfiedChannelWithAllowedFiltersCandidates(t *testing.T) {
	originalCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = originalCache })
	setupDstackTestDB(t)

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
