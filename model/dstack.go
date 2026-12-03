package model

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// dstack 预约授权：dstack-portal 在 deploy 预约就绪/结束时主动推送事件，
// 本模块保存 (用户, 模型, run) 的授权并按 run 限制 new-api 的渠道选择。
const (
	DstackEventRunOnline  = "run.online"
	DstackEventRunOffline = "run.offline"
	DstackEventGrant      = "grant"
	DstackEventRevoke     = "revoke"

	dstackChannelTag = "dstack-reservation"
)

// DstackModel 标记受预约门控的模型。即使对应 run 暂时下线，模型名仍保留，
// 避免同名公共渠道绕过门控。
type DstackModel struct {
	Model      string `json:"model" gorm:"primaryKey;type:varchar(255)"`
	LastSeenAt int64  `json:"last_seen_at" gorm:"not null;default:0"`
}

// DstackRun 记录 dstack deploy run 与 new-api channel 的映射。
type DstackRun struct {
	RunName    string `json:"run_name" gorm:"primaryKey;type:varchar(255)"`
	Model      string `json:"model" gorm:"type:varchar(255);not null;index"`
	ChannelId  int    `json:"channel_id" gorm:"not null;default:0"`
	Endpoint   string `json:"endpoint" gorm:"type:text"`
	Online     bool   `json:"online" gorm:"not null"`
	Revision   int64  `json:"revision" gorm:"not null;default:0"`
	ExpiresAt  int64  `json:"expires_at" gorm:"not null;default:0;index"`
	LastSeenAt int64  `json:"last_seen_at" gorm:"not null;default:0"`
}

// DstackGrant 一个 slot 一行；同一 run 被多个预约共享时就是多行。
// 到期时间由 dstack 下发，即使 revoke 事件丢失也会自然失效。
type DstackGrant struct {
	SlotId    int64  `json:"slot_id" gorm:"primaryKey;autoIncrement:false"`
	Email     string `json:"email" gorm:"type:varchar(255);not null;index:idx_dstack_grant_email_model,priority:1"`
	Model     string `json:"model" gorm:"type:varchar(255);not null;index:idx_dstack_grant_email_model,priority:2"`
	RunName   string `json:"run_name" gorm:"type:varchar(255);not null;index"`
	ExpiresAt int64  `json:"expires_at" gorm:"not null;index"`
	CreatedAt int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

// DstackEventLog 事件幂等表。
type DstackEventLog struct {
	EventId   string `json:"event_id" gorm:"primaryKey;type:varchar(64)"`
	AppliedAt int64  `json:"applied_at" gorm:"not null;index"`
}

// DstackSlotRevision 每个 slot 单调递增，防止乱序事件把过期授权复活。
type DstackSlotRevision struct {
	SlotId   int64 `json:"slot_id" gorm:"primaryKey;autoIncrement:false"`
	Revision int64 `json:"revision" gorm:"not null;default:0"`
}

type DstackRunEvent struct {
	RunName   string `json:"runName"`
	Model     string `json:"model"`
	Endpoint  string `json:"endpoint"`
	ApiKey    string `json:"apiKey"`
	ExpiresAt int64  `json:"expiresAt"`
}

type DstackEvent struct {
	EventId   string          `json:"eventId"`
	Type      string          `json:"type"`
	Revision  int64           `json:"revision"`
	RunName   string          `json:"runName"`
	Model     string          `json:"model"`
	Email     string          `json:"email"`
	SlotId    int64           `json:"slotId"`
	ExpiresAt int64           `json:"expiresAt"`
	Run       *DstackRunEvent `json:"run,omitempty"`
}

type DstackEventResult struct {
	EventId string `json:"eventId"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}

const (
	DstackResultApplied   = "applied"
	DstackResultDuplicate = "duplicate"
	DstackResultIgnored   = "ignored"
	DstackResultRejected  = "rejected"
)

var (
	dstackGateMode     = "off"
	dstackBypassAdmin  = true
	dstackChannelGroup = "default"

	dstackApplyLock sync.Mutex

	dstackCacheLock sync.RWMutex
	dstackModelSet  = map[string]bool{}
	dstackGrantMap  = map[string]map[string][]dstackGrantCacheEntry{}
	dstackRunMap    = map[string]dstackRunCacheEntry{}
)

type dstackGrantCacheEntry struct {
	RunName   string
	ExpiresAt int64
}

type dstackRunCacheEntry struct {
	Model     string
	ChannelId int
	Online    bool
}

func init() {
	InitDstackConfig()
}

// InitDstackConfig 重新读取环境变量；测试可在设置环境变量后再次调用。
func InitDstackConfig() {
	mode := strings.ToLower(strings.TrimSpace(common.GetEnvOrDefaultString("DSTACK_GATE_MODE", "off")))
	switch mode {
	case "off", "shadow", "enforce":
	default:
		mode = "off"
	}
	dstackGateMode = mode
	dstackBypassAdmin = common.GetEnvOrDefaultBool("DSTACK_BYPASS_ADMIN", true)
	dstackChannelGroup = strings.TrimSpace(common.GetEnvOrDefaultString("DSTACK_CHANNEL_GROUP", "default"))
	if dstackChannelGroup == "" {
		dstackChannelGroup = "default"
	}
}

func DstackGateMode() string     { return dstackGateMode }
func DstackBypassAdmin() bool    { return dstackBypassAdmin }
func DstackChannelGroup() string { return dstackChannelGroup }

func normalizeDstackEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// InitDstackCache 从数据库重建只读快照。数据集只有当前预约量级，全量加载即可。
func InitDstackCache() {
	if DB == nil {
		return
	}
	var models []DstackModel
	var grants []DstackGrant
	var runs []DstackRun
	if err := DB.Find(&models).Error; err != nil {
		common.SysError("failed to load dstack models: " + err.Error())
		return
	}
	if err := DB.Find(&grants).Error; err != nil {
		common.SysError("failed to load dstack grants: " + err.Error())
		return
	}
	if err := DB.Find(&runs).Error; err != nil {
		common.SysError("failed to load dstack runs: " + err.Error())
		return
	}

	newModels := make(map[string]bool, len(models))
	for _, item := range models {
		newModels[item.Model] = true
	}
	newGrants := make(map[string]map[string][]dstackGrantCacheEntry)
	for _, grant := range grants {
		email := normalizeDstackEmail(grant.Email)
		if email == "" {
			continue
		}
		byModel := newGrants[email]
		if byModel == nil {
			byModel = make(map[string][]dstackGrantCacheEntry)
			newGrants[email] = byModel
		}
		byModel[grant.Model] = append(byModel[grant.Model], dstackGrantCacheEntry{
			RunName:   grant.RunName,
			ExpiresAt: grant.ExpiresAt,
		})
	}
	newRuns := make(map[string]dstackRunCacheEntry, len(runs))
	for _, run := range runs {
		newRuns[run.RunName] = dstackRunCacheEntry{
			Model:     run.Model,
			ChannelId: run.ChannelId,
			Online:    run.Online,
		}
	}

	dstackCacheLock.Lock()
	dstackModelSet = newModels
	dstackGrantMap = newGrants
	dstackRunMap = newRuns
	dstackCacheLock.Unlock()
}

// IsDstackModel 判断模型是否由 dstack 预约纳管。匹配规则与 token 模型白名单一致。
func IsDstackModel(modelName string) bool {
	if modelName == "" {
		return false
	}
	dstackCacheLock.RLock()
	defer dstackCacheLock.RUnlock()
	if dstackModelSet[modelName] {
		return true
	}
	normalized := ratio_setting.FormatMatchingModelName(modelName)
	return normalized != modelName && dstackModelSet[normalized]
}

// DstackAccess 返回用户对模型的授权状态，以及可路由的 channel 集合。
// hasGrant 为 true 但 allowed 为空时说明预约仍有效、但对应 run 尚未在线。
func DstackAccess(email string, modelName string, now int64) (bool, map[int]bool) {
	email = normalizeDstackEmail(email)
	if email == "" || modelName == "" {
		return false, nil
	}

	names := []string{modelName}
	if normalized := ratio_setting.FormatMatchingModelName(modelName); normalized != modelName {
		names = append(names, normalized)
	}

	dstackCacheLock.RLock()
	defer dstackCacheLock.RUnlock()

	hasGrant := false
	allowed := make(map[int]bool)
	byModel := dstackGrantMap[email]
	if byModel == nil {
		return false, nil
	}
	for _, name := range names {
		for _, grant := range byModel[name] {
			if grant.ExpiresAt <= now {
				continue
			}
			hasGrant = true
			run, ok := dstackRunMap[grant.RunName]
			if !ok || !run.Online || run.ChannelId <= 0 {
				continue
			}
			if run.Model != modelName && run.Model != name {
				continue
			}
			allowed[run.ChannelId] = true
		}
	}
	return hasGrant, allowed
}

// FilterDstackModelsForUser 在 /v1/models 中隐藏用户没有有效授权的预约模型。
func FilterDstackModelsForUser(email string, role int, modelNames []string, now int64) []string {
	if dstackGateMode != "enforce" {
		return modelNames
	}
	if dstackBypassAdmin && role >= common.RoleAdminUser {
		return modelNames
	}
	filtered := make([]string, 0, len(modelNames))
	for _, name := range modelNames {
		if !IsDstackModel(name) {
			filtered = append(filtered, name)
			continue
		}
		if hasGrant, _ := DstackAccess(email, name, now); hasGrant {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

type DstackStatusInfo struct {
	GateMode    string `json:"gateMode"`
	Models      int    `json:"models"`
	Runs        int    `json:"runs"`
	Grants      int    `json:"grants"`
	LastEventAt int64  `json:"lastEventAt"`
}

func DstackStatus() DstackStatusInfo {
	now := common.GetTimestamp()
	dstackCacheLock.RLock()
	info := DstackStatusInfo{
		GateMode: dstackGateMode,
		Models:   len(dstackModelSet),
	}
	for _, run := range dstackRunMap {
		if run.Online {
			info.Runs++
		}
	}
	for _, byModel := range dstackGrantMap {
		for _, grants := range byModel {
			for _, grant := range grants {
				if grant.ExpiresAt > now {
					info.Grants++
				}
			}
		}
	}
	dstackCacheLock.RUnlock()
	if DB != nil {
		var last DstackEventLog
		if err := DB.Order("applied_at DESC").First(&last).Error; err == nil {
			info.LastEventAt = last.AppliedAt
		}
	}
	return info
}

// ApplyDstackEvents 串行应用一批事件。单条事件校验失败以 rejected 返回，
// 数据库错误返回 error 让 dstack 重试整批（eventId 保证幂等）。
func ApplyDstackEvents(events []DstackEvent) ([]DstackEventResult, error) {
	if DB == nil {
		return nil, errors.New("database is not initialized")
	}

	dstackApplyLock.Lock()
	defer dstackApplyLock.Unlock()

	results := make([]DstackEventResult, 0, len(events))
	channelChanged := false
	now := common.GetTimestamp()
	for i := range events {
		result, changed, err := applyDstackEvent(&events[i], now)
		if err != nil {
			InitDstackCache()
			if channelChanged {
				InitChannelCache()
			}
			return results, err
		}
		channelChanged = channelChanged || changed
		results = append(results, result)
	}

	// 只保留一周的历史，避免事件表和过期授权无限增长。
	DB.Where("expires_at < ?", now-7*24*3600).Delete(&DstackGrant{})
	DB.Where("applied_at < ?", now-7*24*3600).Delete(&DstackEventLog{})

	InitDstackCache()
	if channelChanged {
		InitChannelCache()
	}
	return results, nil
}

func applyDstackEvent(event *DstackEvent, now int64) (DstackEventResult, bool, error) {
	result := DstackEventResult{EventId: strings.TrimSpace(event.EventId)}
	if result.EventId == "" || len(result.EventId) > 64 {
		result.Status = DstackResultRejected
		result.Error = "eventId is required and must be at most 64 characters"
		return result, false, nil
	}

	var existing DstackEventLog
	err := DB.First(&existing, "event_id = ?", result.EventId).Error
	if err == nil {
		result.Status = DstackResultDuplicate
		return result, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return result, false, err
	}

	var applied bool
	var ignored bool
	var channelChanged bool
	switch strings.TrimSpace(event.Type) {
	case DstackEventRunOnline:
		applied, ignored, channelChanged, err = applyDstackRunOnline(event, now)
	case DstackEventRunOffline:
		applied, ignored, channelChanged, err = applyDstackRunOffline(event, now)
	case DstackEventGrant:
		applied, ignored, err = applyDstackGrant(event, now)
	case DstackEventRevoke:
		applied, ignored, err = applyDstackRevoke(event, now)
	default:
		result.Status = DstackResultRejected
		result.Error = fmt.Sprintf("unknown event type %q", event.Type)
		return result, false, nil
	}
	if err != nil {
		return result, false, err
	}

	if err := DB.Create(&DstackEventLog{EventId: result.EventId, AppliedAt: now}).Error; err != nil {
		return result, false, err
	}
	switch {
	case ignored:
		result.Status = DstackResultIgnored
	case applied:
		result.Status = DstackResultApplied
	default:
		result.Status = DstackResultIgnored
	}
	return result, channelChanged, nil
}

func applyDstackRunOnline(event *DstackEvent, now int64) (bool, bool, bool, error) {
	run := event.Run
	if run == nil {
		return false, false, false, fmt.Errorf("run.online requires run")
	}
	runName := strings.TrimSpace(run.RunName)
	if runName == "" {
		runName = strings.TrimSpace(event.RunName)
	}
	modelName := strings.TrimSpace(run.Model)
	if modelName == "" {
		modelName = strings.TrimSpace(event.Model)
	}
	endpoint := strings.TrimSpace(run.Endpoint)
	apiKey := strings.TrimSpace(run.ApiKey)
	expiresAt := run.ExpiresAt
	if expiresAt <= 0 {
		expiresAt = event.ExpiresAt
	}
	if runName == "" || modelName == "" || endpoint == "" || apiKey == "" || expiresAt <= 0 {
		return false, false, false, fmt.Errorf("run.online requires runName, model, endpoint, apiKey and expiresAt")
	}

	var existing DstackRun
	err := DB.First(&existing, "run_name = ?", runName).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, false, err
	}
	if err == nil && existing.Revision > event.Revision {
		return false, true, false, nil
	}

	record := DstackRun{
		RunName:    runName,
		Model:      modelName,
		Endpoint:   endpoint,
		Online:     true,
		Revision:   event.Revision,
		ExpiresAt:  expiresAt,
		LastSeenAt: now,
	}
	if err == nil {
		record.ChannelId = existing.ChannelId
	}
	if err := DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&record).Error; err != nil {
		return false, false, false, err
	}
	if err := DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_seen_at"}),
	}).Create(&DstackModel{Model: modelName, LastSeenAt: now}).Error; err != nil {
		return false, false, false, err
	}

	channelId, err := upsertDstackChannel(runName, modelName, endpoint, apiKey, now)
	if err != nil {
		return false, false, false, err
	}
	if channelId != record.ChannelId {
		if err := DB.Model(&DstackRun{}).Where("run_name = ?", runName).Update("channel_id", channelId).Error; err != nil {
			return false, false, false, err
		}
	}
	return true, false, true, nil
}

func applyDstackRunOffline(event *DstackEvent, now int64) (bool, bool, bool, error) {
	runName := strings.TrimSpace(event.RunName)
	if runName == "" && event.Run != nil {
		runName = strings.TrimSpace(event.Run.RunName)
	}
	if runName == "" {
		return false, false, false, fmt.Errorf("run.offline requires runName")
	}

	var existing DstackRun
	err := DB.First(&existing, "run_name = ?", runName).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, false, err
	}
	if err == nil && existing.Revision > event.Revision {
		return false, true, false, nil
	}

	record := DstackRun{
		RunName:    runName,
		Online:     false,
		Revision:   event.Revision,
		LastSeenAt: now,
	}
	if err == nil {
		record.Model = existing.Model
		record.ChannelId = existing.ChannelId
		record.Endpoint = existing.Endpoint
		record.ExpiresAt = existing.ExpiresAt
	}
	if createErr := DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&record).Error; createErr != nil {
		return false, false, false, createErr
	}

	if record.ChannelId <= 0 {
		return true, false, false, nil
	}
	channel, channelErr := GetChannelById(record.ChannelId, true)
	if errors.Is(channelErr, gorm.ErrRecordNotFound) {
		return true, false, false, nil
	}
	if channelErr != nil {
		return false, false, false, channelErr
	}
	channel.Status = common.ChannelStatusManuallyDisabled
	if updateErr := channel.Update(); updateErr != nil {
		return false, false, false, updateErr
	}
	return true, false, true, nil
}

func applyDstackGrant(event *DstackEvent, now int64) (bool, bool, error) {
	email := normalizeDstackEmail(event.Email)
	modelName := strings.TrimSpace(event.Model)
	runName := strings.TrimSpace(event.RunName)
	if email == "" || modelName == "" || runName == "" || event.SlotId <= 0 || event.ExpiresAt <= 0 {
		return false, false, fmt.Errorf("grant requires email, model, runName, slotId and expiresAt")
	}
	if event.ExpiresAt <= now {
		return false, true, nil
	}

	stale, err := dstackSlotRevisionStale(event.SlotId, event.Revision)
	if err != nil {
		return false, false, err
	}
	if stale {
		return false, true, nil
	}

	grant := DstackGrant{
		SlotId:    event.SlotId,
		Email:     email,
		Model:     modelName,
		RunName:   runName,
		ExpiresAt: event.ExpiresAt,
		UpdatedAt: now,
	}
	if err := DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "slot_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"email", "model", "run_name", "expires_at", "updated_at"}),
	}).Create(&grant).Error; err != nil {
		return false, false, err
	}
	if err := DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_seen_at"}),
	}).Create(&DstackModel{Model: modelName, LastSeenAt: now}).Error; err != nil {
		return false, false, err
	}
	if err := upsertDstackSlotRevision(event.SlotId, event.Revision); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func applyDstackRevoke(event *DstackEvent, now int64) (bool, bool, error) {
	if event.SlotId > 0 {
		stale, err := dstackSlotRevisionStale(event.SlotId, event.Revision)
		if err != nil {
			return false, false, err
		}
		if stale {
			return false, true, nil
		}
		if err := DB.Where("slot_id = ?", event.SlotId).Delete(&DstackGrant{}).Error; err != nil {
			return false, false, err
		}
		if err := upsertDstackSlotRevision(event.SlotId, event.Revision); err != nil {
			return false, false, err
		}
		return true, false, nil
	}

	email := normalizeDstackEmail(event.Email)
	modelName := strings.TrimSpace(event.Model)
	runName := strings.TrimSpace(event.RunName)
	if email == "" || modelName == "" {
		return false, false, fmt.Errorf("revoke requires slotId or email and model")
	}
	query := DB.Where("email = ? AND model = ?", email, modelName)
	if runName != "" {
		query = query.Where("run_name = ?", runName)
	}
	if err := query.Delete(&DstackGrant{}).Error; err != nil {
		return false, false, err
	}
	return true, false, nil
}

func dstackSlotRevisionStale(slotId int64, revision int64) (bool, error) {
	var state DstackSlotRevision
	err := DB.First(&state, "slot_id = ?", slotId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state.Revision > revision, nil
}

func upsertDstackSlotRevision(slotId int64, revision int64) error {
	return DB.Clauses(clause.OnConflict{UpdateAll: true}).Create(&DstackSlotRevision{
		SlotId:   slotId,
		Revision: revision,
	}).Error
}

func upsertDstackChannel(runName, modelName, endpoint, apiKey string, now int64) (int, error) {
	name := "dstack-" + runName
	tag := dstackChannelTag

	var existing Channel
	err := DB.Where("name = ? AND tag = ?", name, tag).First(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, err
	}

	channel := &existing
	if err != nil {
		channel = &Channel{
			Name:        name,
			Type:        constant.ChannelTypeOpenAI,
			CreatedTime: now,
		}
	}
	baseURL := endpoint
	weight := uint(1)
	priority := int64(0)
	autoBan := 1
	channel.Name = name
	channel.Type = constant.ChannelTypeOpenAI
	channel.Key = apiKey
	channel.BaseURL = &baseURL
	channel.Models = modelName
	channel.Group = dstackChannelGroup
	channel.Status = common.ChannelStatusEnabled
	channel.Tag = &tag
	channel.Weight = &weight
	channel.Priority = &priority
	channel.AutoBan = &autoBan

	if channel.Id == 0 {
		if err := channel.Insert(); err != nil {
			return 0, err
		}
		return channel.Id, nil
	}
	if err := channel.Update(); err != nil {
		return 0, err
	}
	return channel.Id, nil
}
