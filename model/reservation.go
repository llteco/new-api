package model

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 模型预约授权：外部预约调度器在实例就绪/结束时主动推送事件，
// 本模块保存 (用户, 模型, 实例) 的授权，并按实例限制 new-api 的渠道选择。
const (
	ReservationEventInstanceOnline  = "instance.online"
	ReservationEventInstanceOffline = "instance.offline"
	ReservationEventGrant           = "grant"
	ReservationEventRevoke          = "revoke"

	reservationChannelTag = "model-reservation"
)

// ReservationModel 标记受预约门控的模型。即使对应 instance 暂时下线，模型名仍保留，
// 避免同名公共渠道绕过门控。
type ReservationModel struct {
	Model      string `json:"model" gorm:"primaryKey;type:varchar(255)"`
	LastSeenAt int64  `json:"last_seen_at" gorm:"not null;default:0"`
}

// ReservationInstance 记录上游模型实例与 new-api channel 的映射。
type ReservationInstance struct {
	InstanceId string `json:"instance_id" gorm:"primaryKey;type:varchar(255)"`
	Model      string `json:"model" gorm:"type:varchar(255);not null;index"`
	ChannelId  int    `json:"channel_id" gorm:"not null;default:0"`
	Endpoint   string `json:"endpoint" gorm:"type:text"`
	Online     bool   `json:"online" gorm:"not null"`
	Revision   int64  `json:"revision" gorm:"not null;default:0"`
	ExpiresAt  int64  `json:"expires_at" gorm:"not null;default:0;index"`
	LastSeenAt int64  `json:"last_seen_at" gorm:"not null;default:0"`
}

// ReservationGrant 一个预约一行；同一实例被多个预约共享时就是多行。
// 到期时间由预约调度器下发，即使 revoke 事件丢失也会自然失效。
type ReservationGrant struct {
	ReservationId int64  `json:"reservation_id" gorm:"primaryKey;autoIncrement:false"`
	Email         string `json:"email" gorm:"type:varchar(255);not null;index:idx_reservation_grant_email_model,priority:1"`
	Model         string `json:"model" gorm:"type:varchar(255);not null;index:idx_reservation_grant_email_model,priority:2"`
	InstanceId    string `json:"instance_id" gorm:"type:varchar(255);not null;index"`
	ExpiresAt     int64  `json:"expires_at" gorm:"not null;index"`
	CreatedAt     int64  `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     int64  `json:"updated_at" gorm:"autoUpdateTime"`
}

// ReservationEventLog 事件幂等表。
type ReservationEventLog struct {
	EventId   string `json:"event_id" gorm:"primaryKey;type:varchar(64)"`
	AppliedAt int64  `json:"applied_at" gorm:"not null;index"`
}

// ReservationRevision 每个预约单调递增，防止乱序事件把过期授权复活。
type ReservationRevision struct {
	ReservationId int64 `json:"reservation_id" gorm:"primaryKey;autoIncrement:false"`
	Revision      int64 `json:"revision" gorm:"not null;default:0"`
}

type ReservationInstanceEvent struct {
	InstanceId string `json:"instanceId"`
	Model      string `json:"model"`
	Endpoint   string `json:"endpoint"`
	ApiKey     string `json:"apiKey"`
	ExpiresAt  int64  `json:"expiresAt"`
}

type ReservationEvent struct {
	EventId       string                    `json:"eventId"`
	Type          string                    `json:"type"`
	Revision      int64                     `json:"revision"`
	InstanceId    string                    `json:"instanceId"`
	Model         string                    `json:"model"`
	Email         string                    `json:"email"`
	ReservationId int64                     `json:"reservationId"`
	ExpiresAt     int64                     `json:"expiresAt"`
	Instance      *ReservationInstanceEvent `json:"instance,omitempty"`
}

type ReservationEventResult struct {
	EventId string `json:"eventId"`
	Status  string `json:"status"`
	Error   string `json:"error,omitempty"`
}

const (
	ReservationResultApplied   = "applied"
	ReservationResultDuplicate = "duplicate"
	ReservationResultIgnored   = "ignored"
	ReservationResultRejected  = "rejected"
)

var (
	reservationGateMode     = "off"
	reservationBypassAdmin  = true
	reservationChannelGroup = "default"

	reservationApplyLock sync.Mutex
	// reservationReloadLock 串行化"读库 + 整体替换"，避免并发的重载按旧快照覆盖新快照。
	reservationReloadLock sync.Mutex

	reservationCacheLock   sync.RWMutex
	reservationModelSet    = map[string]bool{}
	reservationGrantMap    = map[string]map[string][]reservationGrantCacheEntry{}
	reservationInstanceMap = map[string]reservationInstanceCacheEntry{}
)

type reservationGrantCacheEntry struct {
	InstanceId string
	ExpiresAt  int64
}

type reservationInstanceCacheEntry struct {
	Model     string
	ChannelId int
	Online    bool
}

func init() {
	InitReservationConfig()
}

// InitReservationConfig 重新读取环境变量；测试可在设置环境变量后再次调用。
// InitResources 在加载 .env 之后也会再次调用，保证 .env 中的配置生效。
func InitReservationConfig() {
	mode := strings.ToLower(strings.TrimSpace(common.GetEnvOrDefaultString("MODEL_RESERVATION_GATE_MODE", "off")))
	switch mode {
	case "off", "shadow", "enforce":
	default:
		mode = "off"
	}
	reservationGateMode = mode
	reservationBypassAdmin = common.GetEnvOrDefaultBool("MODEL_RESERVATION_BYPASS_ADMIN", true)
	reservationChannelGroup = strings.TrimSpace(common.GetEnvOrDefaultString("MODEL_RESERVATION_CHANNEL_GROUP", "default"))
	if reservationChannelGroup == "" {
		reservationChannelGroup = "default"
	}
}

func ReservationGateMode() string     { return reservationGateMode }
func ReservationBypassAdmin() bool    { return reservationBypassAdmin }
func ReservationChannelGroup() string { return reservationChannelGroup }

func normalizeReservationEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// InitReservationCache 从数据库重建只读快照。数据集只有当前预约量级，全量加载即可。
// 读取失败时返回错误并保留原有快照，调用方可据此重试而不是静默沿用旧授权。
func InitReservationCache() error {
	if DB == nil {
		return nil
	}
	reservationReloadLock.Lock()
	defer reservationReloadLock.Unlock()
	var models []ReservationModel
	var grants []ReservationGrant
	var instances []ReservationInstance
	if err := DB.Find(&models).Error; err != nil {
		return fmt.Errorf("load reservation models: %w", err)
	}
	if err := DB.Find(&grants).Error; err != nil {
		return fmt.Errorf("load reservation grants: %w", err)
	}
	if err := DB.Find(&instances).Error; err != nil {
		return fmt.Errorf("load reservation instances: %w", err)
	}

	newModels := make(map[string]bool, len(models))
	for _, item := range models {
		newModels[item.Model] = true
	}
	newGrants := make(map[string]map[string][]reservationGrantCacheEntry)
	for _, grant := range grants {
		email := normalizeReservationEmail(grant.Email)
		if email == "" {
			continue
		}
		byModel := newGrants[email]
		if byModel == nil {
			byModel = make(map[string][]reservationGrantCacheEntry)
			newGrants[email] = byModel
		}
		byModel[grant.Model] = append(byModel[grant.Model], reservationGrantCacheEntry{
			InstanceId: grant.InstanceId,
			ExpiresAt:  grant.ExpiresAt,
		})
	}
	newInstances := make(map[string]reservationInstanceCacheEntry, len(instances))
	for _, instance := range instances {
		newInstances[instance.InstanceId] = reservationInstanceCacheEntry{
			Model:     instance.Model,
			ChannelId: instance.ChannelId,
			Online:    instance.Online,
		}
	}

	reservationCacheLock.Lock()
	reservationModelSet = newModels
	reservationGrantMap = newGrants
	reservationInstanceMap = newInstances
	reservationCacheLock.Unlock()
	return nil
}

// SyncReservationCache 周期性从数据库重建预约快照。多节点部署下，事件只会触达
// 处理该批请求的节点；其他节点必须靠周期性重载才能看到新增/撤销的授权。
func SyncReservationCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		if err := InitReservationCache(); err != nil {
			common.SysError("failed to sync reservation cache: " + err.Error())
		}
	}
}

// IsReservationModel 判断模型是否由预约纳管。匹配规则与 token 模型白名单一致。
func IsReservationModel(modelName string) bool {
	if modelName == "" {
		return false
	}
	reservationCacheLock.RLock()
	defer reservationCacheLock.RUnlock()
	if reservationModelSet[modelName] {
		return true
	}
	normalized := ratio_setting.FormatMatchingModelName(modelName)
	return normalized != modelName && reservationModelSet[normalized]
}

// ReservationAccess 返回用户对模型的授权状态，以及可路由的 channel 集合。
// hasGrant 为 true 但 allowed 为空时说明预约仍有效、但对应 instance 尚未在线。
func ReservationAccess(email string, modelName string, now int64) (bool, map[int]bool) {
	email = normalizeReservationEmail(email)
	if email == "" || modelName == "" {
		return false, nil
	}

	names := []string{modelName}
	if normalized := ratio_setting.FormatMatchingModelName(modelName); normalized != modelName {
		names = append(names, normalized)
	}

	reservationCacheLock.RLock()
	defer reservationCacheLock.RUnlock()

	hasGrant := false
	allowed := make(map[int]bool)
	byModel := reservationGrantMap[email]
	if byModel == nil {
		return false, nil
	}
	for _, name := range names {
		for _, grant := range byModel[name] {
			if grant.ExpiresAt <= now {
				continue
			}
			hasGrant = true
			instance, ok := reservationInstanceMap[grant.InstanceId]
			if !ok || !instance.Online || instance.ChannelId <= 0 {
				continue
			}
			if instance.Model != modelName && instance.Model != name {
				continue
			}
			allowed[instance.ChannelId] = true
		}
	}
	return hasGrant, allowed
}

// FilterReservationModelsForUser 在 /v1/models 中隐藏用户没有有效授权的预约模型。
func FilterReservationModelsForUser(email string, role int, modelNames []string, now int64) []string {
	if reservationGateMode != "enforce" {
		return modelNames
	}
	if reservationBypassAdmin && role >= common.RoleAdminUser {
		return modelNames
	}
	filtered := make([]string, 0, len(modelNames))
	for _, name := range modelNames {
		if !IsReservationModel(name) {
			filtered = append(filtered, name)
			continue
		}
		if hasGrant, _ := ReservationAccess(email, name, now); hasGrant {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

type ReservationStatusInfo struct {
	GateMode    string `json:"gateMode"`
	Models      int    `json:"models"`
	Instances   int    `json:"instances"`
	Grants      int    `json:"grants"`
	LastEventAt int64  `json:"lastEventAt"`
}

func ReservationStatus() ReservationStatusInfo {
	now := common.GetTimestamp()
	reservationCacheLock.RLock()
	info := ReservationStatusInfo{
		GateMode: reservationGateMode,
		Models:   len(reservationModelSet),
	}
	for _, instance := range reservationInstanceMap {
		if instance.Online {
			info.Instances++
		}
	}
	for _, byModel := range reservationGrantMap {
		for _, grants := range byModel {
			for _, grant := range grants {
				if grant.ExpiresAt > now {
					info.Grants++
				}
			}
		}
	}
	reservationCacheLock.RUnlock()
	if DB != nil {
		var last ReservationEventLog
		if err := DB.Order("applied_at DESC").First(&last).Error; err == nil {
			info.LastEventAt = last.AppliedAt
		}
	}
	return info
}

// ApplyReservationEvents 串行应用一批事件。单条事件校验失败以 rejected 返回，
// 数据库错误返回 error 让 reservation 重试整批（eventId 保证幂等）。
func ApplyReservationEvents(events []ReservationEvent) ([]ReservationEventResult, error) {
	if DB == nil {
		return nil, errors.New("database is not initialized")
	}

	reservationApplyLock.Lock()
	defer reservationApplyLock.Unlock()

	results := make([]ReservationEventResult, 0, len(events))
	channelChanged := false
	now := common.GetTimestamp()
	for i := range events {
		result, changed, err := applyReservationEvent(&events[i], now)
		if err != nil {
			if reloadErr := InitReservationCache(); reloadErr != nil {
				common.SysError("failed to reload reservation cache: " + reloadErr.Error())
			}
			if channelChanged {
				InitChannelCache()
			}
			return results, err
		}
		channelChanged = channelChanged || changed
		results = append(results, result)
	}

	// 只保留一周的历史，避免事件表和过期授权无限增长。
	DB.Where("expires_at < ?", now-7*24*3600).Delete(&ReservationGrant{})
	DB.Where("applied_at < ?", now-7*24*3600).Delete(&ReservationEventLog{})

	// 快照重建失败时必须返回错误：调用方会重试整批，而不会把"已撤销但仍在本
	// 进程缓存中生效"的授权当成成功。
	if err := InitReservationCache(); err != nil {
		return results, err
	}
	if channelChanged {
		InitChannelCache()
	}
	return results, nil
}

// reservationEventInvalidError 表示事件本身非法（不可重试），对应 rejected。
type reservationEventInvalidError struct {
	msg string
}

func (e *reservationEventInvalidError) Error() string { return e.msg }

func invalidReservationEvent(format string, args ...any) error {
	return &reservationEventInvalidError{msg: fmt.Sprintf(format, args...)}
}

func applyReservationEvent(event *ReservationEvent, now int64) (ReservationEventResult, bool, error) {
	result := ReservationEventResult{EventId: strings.TrimSpace(event.EventId)}
	if result.EventId == "" || len(result.EventId) > 64 {
		result.Status = ReservationResultRejected
		result.Error = "eventId is required and must be at most 64 characters"
		return result, false, nil
	}

	var existing ReservationEventLog
	err := DB.First(&existing, "event_id = ?", result.EventId).Error
	if err == nil {
		result.Status = ReservationResultDuplicate
		return result, false, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return result, false, err
	}

	var applied bool
	var ignored bool
	var channelChanged bool
	// 每个事件及其幂等记录在同一事务内提交：既保证状态与 revision 的读改写原子，
	// 也避免事件已生效但幂等记录缺失导致重放重复生效。
	txErr := DB.Transaction(func(tx *gorm.DB) error {
		var handlerErr error
		switch strings.TrimSpace(event.Type) {
		case ReservationEventInstanceOnline:
			applied, ignored, channelChanged, handlerErr = applyReservationInstanceOnline(tx, event, now)
		case ReservationEventInstanceOffline:
			applied, ignored, channelChanged, handlerErr = applyReservationInstanceOffline(tx, event, now)
		case ReservationEventGrant:
			applied, ignored, handlerErr = applyReservationGrant(tx, event, now)
		case ReservationEventRevoke:
			applied, ignored, handlerErr = applyReservationRevoke(tx, event, now)
		default:
			return invalidReservationEvent("unknown event type %q", event.Type)
		}
		if handlerErr != nil {
			return handlerErr
		}
		return tx.Create(&ReservationEventLog{EventId: result.EventId, AppliedAt: now}).Error
	})
	if txErr != nil {
		var invalid *reservationEventInvalidError
		if errors.As(txErr, &invalid) {
			result.Status = ReservationResultRejected
			result.Error = invalid.msg
			return result, false, nil
		}
		return result, false, txErr
	}
	switch {
	case ignored:
		result.Status = ReservationResultIgnored
	case applied:
		result.Status = ReservationResultApplied
	default:
		result.Status = ReservationResultIgnored
	}
	return result, channelChanged, nil
}

func applyReservationInstanceOnline(tx *gorm.DB, event *ReservationEvent, now int64) (bool, bool, bool, error) {
	instance := event.Instance
	if instance == nil {
		return false, false, false, invalidReservationEvent("instance.online requires instance")
	}
	instanceId := strings.TrimSpace(instance.InstanceId)
	if instanceId == "" {
		instanceId = strings.TrimSpace(event.InstanceId)
	}
	modelName := strings.TrimSpace(instance.Model)
	if modelName == "" {
		modelName = strings.TrimSpace(event.Model)
	}
	endpoint := strings.TrimSpace(instance.Endpoint)
	apiKey := strings.TrimSpace(instance.ApiKey)
	expiresAt := instance.ExpiresAt
	if expiresAt <= 0 {
		expiresAt = event.ExpiresAt
	}
	if instanceId == "" || modelName == "" || endpoint == "" || apiKey == "" || expiresAt <= 0 {
		return false, false, false, invalidReservationEvent("instance.online requires instanceId, model, endpoint, apiKey and expiresAt")
	}

	var existing ReservationInstance
	err := lockForUpdate(tx).First(&existing, "instance_id = ?", instanceId).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, false, err
	}
	if err == nil && existing.Revision > event.Revision {
		return false, true, false, nil
	}

	record := ReservationInstance{
		InstanceId: instanceId,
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
	if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&record).Error; err != nil {
		return false, false, false, err
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_seen_at"}),
	}).Create(&ReservationModel{Model: modelName, LastSeenAt: now}).Error; err != nil {
		return false, false, false, err
	}

	channelId, err := upsertReservationChannel(tx, instanceId, modelName, endpoint, apiKey, now)
	if err != nil {
		return false, false, false, err
	}
	if channelId != record.ChannelId {
		if err := tx.Model(&ReservationInstance{}).Where("instance_id = ?", instanceId).Update("channel_id", channelId).Error; err != nil {
			return false, false, false, err
		}
	}
	return true, false, true, nil
}

func applyReservationInstanceOffline(tx *gorm.DB, event *ReservationEvent, now int64) (bool, bool, bool, error) {
	instanceId := strings.TrimSpace(event.InstanceId)
	if instanceId == "" && event.Instance != nil {
		instanceId = strings.TrimSpace(event.Instance.InstanceId)
	}
	if instanceId == "" {
		return false, false, false, invalidReservationEvent("instance.offline requires instanceId")
	}

	var existing ReservationInstance
	err := lockForUpdate(tx).First(&existing, "instance_id = ?", instanceId).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, false, err
	}
	if err == nil && existing.Revision > event.Revision {
		return false, true, false, nil
	}

	record := ReservationInstance{
		InstanceId: instanceId,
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
	if createErr := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&record).Error; createErr != nil {
		return false, false, false, createErr
	}

	if record.ChannelId <= 0 {
		return true, false, false, nil
	}
	var channel Channel
	channelErr := tx.First(&channel, "id = ?", record.ChannelId).Error
	if errors.Is(channelErr, gorm.ErrRecordNotFound) {
		return true, false, false, nil
	}
	if channelErr != nil {
		return false, false, false, channelErr
	}
	channel.Status = common.ChannelStatusManuallyDisabled
	if updateErr := tx.Model(&channel).Update("status", common.ChannelStatusManuallyDisabled).Error; updateErr != nil {
		return false, false, false, updateErr
	}
	if updateErr := channel.UpdateAbilities(tx); updateErr != nil {
		return false, false, false, updateErr
	}
	return true, false, true, nil
}

func applyReservationGrant(tx *gorm.DB, event *ReservationEvent, now int64) (bool, bool, error) {
	email := normalizeReservationEmail(event.Email)
	modelName := strings.TrimSpace(event.Model)
	instanceId := strings.TrimSpace(event.InstanceId)
	if email == "" || modelName == "" || instanceId == "" || event.ReservationId <= 0 || event.ExpiresAt <= 0 {
		return false, false, invalidReservationEvent("grant requires email, model, instanceId, reservationId and expiresAt")
	}

	stale, revisionExists, err := reservationRevisionStale(tx, event.ReservationId, event.Revision)
	if err != nil {
		return false, false, err
	}
	if stale {
		return false, true, nil
	}
	// 新 revision 把授权缩短为"已过期"时，必须同时清除旧的更长授权并推进 revision，
	// 否则旧 expiresAt 会继续生效，延迟到达的旧 revision 也不会被判为过期。
	if event.ExpiresAt <= now {
		deleted := tx.Where("reservation_id = ?", event.ReservationId).Delete(&ReservationGrant{})
		if deleted.Error != nil {
			return false, false, deleted.Error
		}
		if err := writeReservationRevision(tx, event.ReservationId, event.Revision, revisionExists); err != nil {
			return false, false, err
		}
		return deleted.RowsAffected > 0, deleted.RowsAffected == 0, nil
	}

	grant := ReservationGrant{
		ReservationId: event.ReservationId,
		Email:         email,
		Model:         modelName,
		InstanceId:    instanceId,
		ExpiresAt:     event.ExpiresAt,
		UpdatedAt:     now,
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "reservation_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"email", "model", "instance_id", "expires_at", "updated_at"}),
	}).Create(&grant).Error; err != nil {
		return false, false, err
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "model"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_seen_at"}),
	}).Create(&ReservationModel{Model: modelName, LastSeenAt: now}).Error; err != nil {
		return false, false, err
	}
	if err := writeReservationRevision(tx, event.ReservationId, event.Revision, revisionExists); err != nil {
		return false, false, err
	}
	return true, false, nil
}

func applyReservationRevoke(tx *gorm.DB, event *ReservationEvent, now int64) (bool, bool, error) {
	if event.ReservationId > 0 {
		stale, revisionExists, err := reservationRevisionStale(tx, event.ReservationId, event.Revision)
		if err != nil {
			return false, false, err
		}
		if stale {
			return false, true, nil
		}
		if err := tx.Where("reservation_id = ?", event.ReservationId).Delete(&ReservationGrant{}).Error; err != nil {
			return false, false, err
		}
		if err := writeReservationRevision(tx, event.ReservationId, event.Revision, revisionExists); err != nil {
			return false, false, err
		}
		return true, false, nil
	}

	email := normalizeReservationEmail(event.Email)
	modelName := strings.TrimSpace(event.Model)
	instanceId := strings.TrimSpace(event.InstanceId)
	if email == "" || modelName == "" {
		return false, false, invalidReservationEvent("revoke requires reservationId or email and model")
	}
	query := tx.Where("email = ? AND model = ?", email, modelName)
	if instanceId != "" {
		query = query.Where("instance_id = ?", instanceId)
	}
	if err := query.Delete(&ReservationGrant{}).Error; err != nil {
		return false, false, err
	}
	return true, false, nil
}

// reservationRevisionStale 在事务内锁定 revision 行后比较，保证跨节点的读改写原子：
// 并发节点无法在检查之后把 revision 回退或复活已撤销的授权。
// revisionExists 表示该预约是否已有 revision 记录，供写入时选择插入或单调更新。
func reservationRevisionStale(tx *gorm.DB, reservationId int64, revision int64) (stale bool, revisionExists bool, err error) {
	var state ReservationRevision
	err = lockForUpdate(tx).First(&state, "reservation_id = ?", reservationId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return state.Revision > revision, true, nil
}

// writeReservationRevision 推进 revision。行不存在时用 INSERT：并发节点同时插入
// 会因主键冲突让本次事务失败并重试，重试时走锁定分支，revision 因此只会前进。
func writeReservationRevision(tx *gorm.DB, reservationId int64, revision int64, revisionExists bool) error {
	if !revisionExists {
		return tx.Create(&ReservationRevision{ReservationId: reservationId, Revision: revision}).Error
	}
	return tx.Model(&ReservationRevision{}).
		Where("reservation_id = ? AND revision < ?", reservationId, revision).
		Update("revision", revision).Error
}

func upsertReservationChannel(tx *gorm.DB, instanceId, modelName, endpoint, apiKey string, now int64) (int, error) {
	name := "reservation-" + instanceId
	tag := reservationChannelTag

	var existing Channel
	err := tx.Where("name = ? AND tag = ?", name, tag).First(&existing).Error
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
	channel.Group = reservationChannelGroup
	channel.Status = common.ChannelStatusEnabled
	channel.Tag = &tag
	channel.Weight = &weight
	channel.Priority = &priority
	channel.AutoBan = &autoBan

	if channel.Id == 0 {
		if err := tx.Create(channel).Error; err != nil {
			return 0, err
		}
		if err := channel.AddAbilities(tx); err != nil {
			return 0, err
		}
		return channel.Id, nil
	}
	if err := tx.Model(channel).Updates(channel).Error; err != nil {
		return 0, err
	}
	if err := channel.UpdateAbilities(tx); err != nil {
		return 0, err
	}
	return channel.Id, nil
}
