package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupDstackControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(
		&model.Channel{},
		&model.Ability{},
		&model.DstackModel{},
		&model.DstackRun{},
		&model.DstackGrant{},
		&model.DstackEventLog{},
		&model.DstackSlotRevision{},
	))

	originalCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	model.InitDstackConfig()
	model.InitDstackCache()
	model.InitChannelCache()
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalCache
		model.InitDstackConfig()
		_ = sqlDB.Close()
	})
	return db
}

func TestDstackEventsHandlerAppliesBatch(t *testing.T) {
	setupDstackControllerTestDB(t)
	now := common.GetTimestamp()

	payload := struct {
		BatchId string              `json:"batchId"`
		Events  []model.DstackEvent `json:"events"`
	}{
		BatchId: "batch-1",
		Events: []model.DstackEvent{
			{
				EventId:  "run-http-online",
				Type:     model.DstackEventRunOnline,
				Revision: 1,
				Run: &model.DstackRunEvent{
					RunName:   "http-run",
					Model:     "dstack-http-model",
					Endpoint:  "http://http-run-http.dstack.svc.cluster.local:8000",
					ApiKey:    "sk-http",
					ExpiresAt: now + 3600,
				},
			},
			{
				EventId:   "grant-http-1",
				Type:      model.DstackEventGrant,
				Revision:  1,
				RunName:   "http-run",
				Model:     "dstack-http-model",
				Email:     "alice@example.com",
				SlotId:    501,
				ExpiresAt: now + 3600,
			},
		},
	}
	body, err := common.Marshal(payload)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/internal/dstack/events", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")

	DstackEvents(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                      `json:"success"`
		Data    []model.DstackEventResult `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	require.Len(t, response.Data, 2)
	assert.Equal(t, model.DstackResultApplied, response.Data[0].Status)
	assert.Equal(t, model.DstackResultApplied, response.Data[1].Status)

	var channel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "dstack-http-run").First(&channel).Error)
	assert.Equal(t, "dstack-http-model", channel.Models)

	var grant model.DstackGrant
	require.NoError(t, model.DB.First(&grant, "slot_id = ?", 501).Error)
	assert.Equal(t, "alice@example.com", grant.Email)
}

func TestDstackEventsHandlerRejectsBadRequests(t *testing.T) {
	setupDstackControllerTestDB(t)

	const eventsPath = "/api/internal/dstack/events"
	tests := []struct {
		name string
		body string
	}{
		{name: "invalid json", body: `{`},
		{name: "empty events", body: `{"events":[]}`},
		{
			name: "too many events",
			body: func() string {
				events := make([]model.DstackEvent, maxDstackEventsPerBatch+1)
				for i := range events {
					events[i] = model.DstackEvent{EventId: fmt.Sprintf("e-%d", i)}
				}
				data, err := common.Marshal(map[string]any{"events": events})
				require.NoError(t, err)
				return string(data)
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(http.MethodPost, eventsPath, strings.NewReader(test.body))
			c.Request.Header.Set("Content-Type", "application/json")

			DstackEvents(c)
			assert.Equal(t, http.StatusBadRequest, recorder.Code)
		})
	}
}

func TestDstackStatusHandlerReportsCounts(t *testing.T) {
	setupDstackControllerTestDB(t)
	now := common.GetTimestamp()

	_, err := model.ApplyDstackEvents([]model.DstackEvent{
		{
			EventId:  "run-status-online",
			Type:     model.DstackEventRunOnline,
			Revision: 1,
			Run: &model.DstackRunEvent{
				RunName:   "status-run",
				Model:     "dstack-status-model",
				Endpoint:  "http://status-run-http.dstack.svc.cluster.local:8000",
				ApiKey:    "sk-status",
				ExpiresAt: now + 3600,
			},
		},
		{
			EventId:   "grant-status-1",
			Type:      model.DstackEventGrant,
			Revision:  1,
			RunName:   "status-run",
			Model:     "dstack-status-model",
			Email:     "alice@example.com",
			SlotId:    601,
			ExpiresAt: now + 3600,
		},
	})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/internal/dstack/status", nil)

	DstackStatus(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                   `json:"success"`
		Data    model.DstackStatusInfo `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, 1, response.Data.Models)
	assert.Equal(t, 1, response.Data.Runs)
	assert.GreaterOrEqual(t, response.Data.Grants, 1)
	assert.NotZero(t, response.Data.LastEventAt)
}
