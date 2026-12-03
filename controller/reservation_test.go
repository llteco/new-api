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

func setupReservationControllerTestDB(t *testing.T) *gorm.DB {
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
		&model.ReservationModel{},
		&model.ReservationInstance{},
		&model.ReservationGrant{},
		&model.ReservationEventLog{},
		&model.ReservationRevision{},
	))

	originalCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	model.InitReservationConfig()
	require.NoError(t, model.InitReservationCache())
	model.InitChannelCache()
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalCache
		model.InitReservationConfig()
		_ = sqlDB.Close()
	})
	return db
}

func TestReservationEventsHandlerAppliesBatch(t *testing.T) {
	setupReservationControllerTestDB(t)
	now := common.GetTimestamp()

	payload := struct {
		BatchId string                   `json:"batchId"`
		Events  []model.ReservationEvent `json:"events"`
	}{
		BatchId: "batch-1",
		Events: []model.ReservationEvent{
			{
				EventId:  "instance-http-online",
				Type:     model.ReservationEventInstanceOnline,
				Revision: 1,
				Instance: &model.ReservationInstanceEvent{
					InstanceId: "http-inst",
					Model:      "reservation-http-model",
					Endpoint:   "http://http-inst-http.reservation.svc.cluster.local:8000",
					ApiKey:     "sk-http",
					ExpiresAt:  now + 3600,
				},
			},
			{
				EventId:       "grant-http-1",
				Type:          model.ReservationEventGrant,
				Revision:      1,
				InstanceId:    "http-inst",
				Model:         "reservation-http-model",
				Email:         "alice@example.com",
				ReservationId: 501,
				ExpiresAt:     now + 3600,
			},
		},
	}
	body, err := common.Marshal(payload)
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/internal/model-reservations/events", strings.NewReader(string(body)))
	c.Request.Header.Set("Content-Type", "application/json")

	ReservationEvents(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                           `json:"success"`
		Data    []model.ReservationEventResult `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	require.Len(t, response.Data, 2)
	assert.Equal(t, model.ReservationResultApplied, response.Data[0].Status)
	assert.Equal(t, model.ReservationResultApplied, response.Data[1].Status)

	var channel model.Channel
	require.NoError(t, model.DB.Where("name = ?", "reservation-http-inst").First(&channel).Error)
	assert.Equal(t, "reservation-http-model", channel.Models)

	var grant model.ReservationGrant
	require.NoError(t, model.DB.First(&grant, "reservation_id = ?", 501).Error)
	assert.Equal(t, "alice@example.com", grant.Email)
}

func TestReservationEventsHandlerRejectsBadRequests(t *testing.T) {
	setupReservationControllerTestDB(t)

	const eventsPath = "/api/internal/model-reservations/events"
	tests := []struct {
		name string
		body string
	}{
		{name: "invalid json", body: `{`},
		{name: "empty events", body: `{"events":[]}`},
		{
			name: "too many events",
			body: func() string {
				events := make([]model.ReservationEvent, maxReservationEventsPerBatch+1)
				for i := range events {
					events[i] = model.ReservationEvent{EventId: fmt.Sprintf("e-%d", i)}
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

			ReservationEvents(c)
			assert.Equal(t, http.StatusBadRequest, recorder.Code)
		})
	}
}

func TestReservationStatusHandlerReportsCounts(t *testing.T) {
	setupReservationControllerTestDB(t)
	now := common.GetTimestamp()

	_, err := model.ApplyReservationEvents([]model.ReservationEvent{
		{
			EventId:  "instance-status-online",
			Type:     model.ReservationEventInstanceOnline,
			Revision: 1,
			Instance: &model.ReservationInstanceEvent{
				InstanceId: "status-inst",
				Model:      "reservation-status-model",
				Endpoint:   "http://status-inst-http.reservation.svc.cluster.local:8000",
				ApiKey:     "sk-status",
				ExpiresAt:  now + 3600,
			},
		},
		{
			EventId:       "grant-status-1",
			Type:          model.ReservationEventGrant,
			Revision:      1,
			InstanceId:    "status-inst",
			Model:         "reservation-status-model",
			Email:         "alice@example.com",
			ReservationId: 601,
			ExpiresAt:     now + 3600,
		},
	})
	require.NoError(t, err)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/internal/model-reservations/status", nil)

	ReservationStatus(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool                        `json:"success"`
		Data    model.ReservationStatusInfo `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Equal(t, 1, response.Data.Models)
	assert.Equal(t, 1, response.Data.Instances)
	assert.GreaterOrEqual(t, response.Data.Grants, 1)
	assert.NotZero(t, response.Data.LastEventAt)
}
