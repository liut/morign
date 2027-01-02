// This file is generated - Do Not Edit.

package stores

import (
	"context"

	"github.com/liut/morign/pkg/models/convo"
)

type ConvoUser = convo.User

// type ConvoChatTurn = convo.ChatTurn
// type ConvoMemory = convo.Memory
// type ConvoMessage = convo.Message
// type ConvoSession = convo.Session
// type ConvoThirdUser = convo.ThirdUser
// type ConvoToolRecord = convo.ToolRecord
// type ConvoTurnEvent = convo.TurnEvent
// type ConvoUsageRecord = convo.UsageRecord

func init() {
	RegisterModel((*convo.Session)(nil), (*convo.Message)(nil), (*convo.UsageRecord)(nil), (*convo.ChatTurn)(nil), (*convo.TurnEvent)(nil), (*convo.ToolRecord)(nil), (*convo.User)(nil), (*convo.ThirdUser)(nil), (*convo.Memory)(nil))
}

type ConvoStore interface {
	ConvoStoreX

	ListSession(ctx context.Context, spec *ConvoSessionSpec) (data convo.Sessions, total int, err error)
	GetSession(ctx context.Context, id string) (obj *convo.Session, err error)
	UpdateSession(ctx context.Context, id string, in convo.SessionSet) error
	DeleteSession(ctx context.Context, id string) error

	ListMessage(ctx context.Context, spec *ConvoMessageSpec) (data convo.Messages, total int, err error)
	GetMessage(ctx context.Context, id string) (obj *convo.Message, err error)
	CreateMessage(ctx context.Context, in convo.MessageBasic) (obj *convo.Message, err error)
	DeleteMessage(ctx context.Context, id string) error

	ListUser(ctx context.Context, spec *ConvoUserSpec) (data convo.Users, total int, err error)
	GetUser(ctx context.Context, id string) (obj *convo.User, err error)
	CreateUser(ctx context.Context, in convo.UserBasic) (obj *convo.User, err error)
	UpdateUser(ctx context.Context, id string, in convo.UserSet) error
	DeleteUser(ctx context.Context, id string) error

	ListThirdUser(ctx context.Context, spec *ConvoThirdUserSpec) (data convo.ThirdUsers, total int, err error)
	GetThirdUser(ctx context.Context, id string) (obj *convo.ThirdUser, err error)
	DeleteThirdUser(ctx context.Context, id string) error

	ListMemory(ctx context.Context, spec *ConvoMemorySpec) (data convo.Memories, total int, err error)
	GetMemory(ctx context.Context, id string) (obj *convo.Memory, err error)
	CreateMemory(ctx context.Context, in convo.MemoryBasic) (obj *convo.Memory, err error)
	UpdateMemory(ctx context.Context, id string, in convo.MemorySet) error
	DeleteMemory(ctx context.Context, id string) error

	ListUsageRecord(ctx context.Context, spec *ConvoUsageRecordSpec) (data convo.UsageRecords, total int, err error)
	GetUsageRecord(ctx context.Context, id string) (obj *convo.UsageRecord, err error)
	CreateUsageRecord(ctx context.Context, in convo.UsageRecordBasic) (obj *convo.UsageRecord, err error)
	DeleteUsageRecord(ctx context.Context, id string) error

	ListChatTurn(ctx context.Context, spec *ConvoChatTurnSpec) (data convo.ChatTurns, total int, err error)
	GetChatTurn(ctx context.Context, id string) (obj *convo.ChatTurn, err error)
	CreateChatTurn(ctx context.Context, in convo.ChatTurnBasic) (obj *convo.ChatTurn, err error)
	UpdateChatTurn(ctx context.Context, id string, in convo.ChatTurnSet) error
	DeleteChatTurn(ctx context.Context, id string) error

	ListTurnEvent(ctx context.Context, spec *ConvoTurnEventSpec) (data convo.TurnEvents, total int, err error)
	GetTurnEvent(ctx context.Context, id string) (obj *convo.TurnEvent, err error)
	CreateTurnEvent(ctx context.Context, in convo.TurnEventBasic) (obj *convo.TurnEvent, err error)
	UpdateTurnEvent(ctx context.Context, id string, in convo.TurnEventSet) error
	DeleteTurnEvent(ctx context.Context, id string) error

	ListToolRecord(ctx context.Context, spec *ConvoToolRecordSpec) (data convo.ToolRecords, total int, err error)
	GetToolRecord(ctx context.Context, id string) (obj *convo.ToolRecord, err error)
	CreateToolRecord(ctx context.Context, in convo.ToolRecordBasic) (obj *convo.ToolRecord, err error)
	UpdateToolRecord(ctx context.Context, id string, in convo.ToolRecordSet) error
	DeleteToolRecord(ctx context.Context, id string) error
}

type ConvoSessionSpec struct {
	PageSpec
	ModelSpec

	// 标题
	Title string `extensions:"x-order=A" form:"title" json:"title"`
	// 状态
	//  * `open` - 开启
	//  * `closed` - 关闭
	Status convo.SessionStatus `extensions:"x-order=B" form:"status" json:"status" swaggertype:"string"`
	// 频道
	Channel string `extensions:"x-order=C" form:"channel" json:"channel"`
	// 所有者编号 (多值使用逗号分隔)
	OwnerID string `extensions:"x-order=D" form:"owner" json:"owner,omitempty"`
}

func (spec *ConvoSessionSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftMatch(q, "title", spec.Title, false)
	q, _ = siftEqual(q, "status", spec.Status, false)
	q, _ = siftICE(q, "channel", spec.Channel, false)
	q, _ = siftOIDs(q, "owner_id", spec.OwnerID, false)

	return q
}

type ConvoMessageSpec struct {
	PageSpec
	ModelSpec

	// 会话编号
	SessionID string `extensions:"x-order=A" form:"session" json:"session"`
	// 角色
	Role string `extensions:"x-order=B" form:"role" json:"role"`
	// 轮次编号
	TurnID string `extensions:"x-order=C" form:"turnId" json:"turnId"`
	// 归属用户
	OwnerID string `extensions:"x-order=D" form:"ownerId" json:"ownerId"`
}

func (spec *ConvoMessageSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "session_id", spec.SessionID, false)
	q, _ = siftMatch(q, "role", spec.Role, false)
	q, _ = siftOID(q, "turn_id", spec.TurnID, false)
	q, _ = siftOID(q, "owner_id", spec.OwnerID, false)

	return q
}

type ConvoUserSpec struct {
	PageSpec
	ModelSpec

	// 登录名 唯一
	Username string `extensions:"x-order=A" form:"username" json:"username"`
	// 昵称
	Nickname string `extensions:"x-order=B" form:"nickname" json:"nickname"`
	// 邮箱
	Email string `extensions:"x-order=C" form:"email" json:"email,omitempty"`
	// 电话
	Phone string `extensions:"x-order=D" form:"phone" json:"phone,omitempty"`
}

func (spec *ConvoUserSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftMatch(q, "username", spec.Username, false)
	q, _ = siftMatch(q, "nickname", spec.Nickname, false)
	q, _ = siftMatch(q, "email", spec.Email, false)
	q, _ = siftMatch(q, "phone", spec.Phone, false)

	return q
}
func (spec *ConvoUserSpec) CanSort(k string) bool {
	switch k {
	case "email":
		return true
	default:
		return spec.ModelSpec.CanSort(k)
	}
}

type ConvoThirdUserSpec struct {
	PageSpec
	ModelSpec

	// 所有人编号
	OwnerID string `extensions:"x-order=A" form:"ownerID" json:"ownerID"`
}

func (spec *ConvoThirdUserSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "owner_id", spec.OwnerID, false)

	return q
}

type ConvoMemorySpec struct {
	PageSpec
	ModelSpec

	// 所有人编号
	OwnerID string `extensions:"x-order=A" form:"ownerID" json:"ownerID"`
	// 关键点
	Key string `extensions:"x-order=B" form:"key" json:"key"`
	// 分类
	Cate string `extensions:"x-order=C" form:"cate" json:"cate"`
	// 分层  (working/short-term/long-term)
	Tier string `extensions:"x-order=D" form:"tier" json:"tier"`
	// 查全部（含内容）
	IsFull bool `extensions:"x-order=E" form:"full" json:"full"`
	// 只查询自己的
	IsOwner bool `extensions:"x-order=F" form:"own" json:"own"`
}

func (spec *ConvoMemorySpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "owner_id", spec.OwnerID, false)
	q, _ = siftMatch(q, "key", spec.Key, false)
	q, _ = siftMatch(q, "cate", spec.Cate, false)
	q, _ = siftMatch(q, "tier", spec.Tier, false)

	return q
}
func (spec *ConvoMemorySpec) CanSort(k string) bool {
	switch k {
	case "key":
		return true
	default:
		return spec.ModelSpec.CanSort(k)
	}
}

type ConvoUsageRecordSpec struct {
	PageSpec
	ModelSpec

	// 会话编号
	SessionID string `extensions:"x-order=A" form:"session" json:"session"`
}

func (spec *ConvoUsageRecordSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "session_id", spec.SessionID, false)

	return q
}

type ConvoChatTurnSpec struct {
	PageSpec
	ModelSpec

	// 会话编号
	SessionID string `extensions:"x-order=A" form:"session" json:"session"`
	// 幂等键
	IdempotencyKey string `extensions:"x-order=B" form:"idempotencyKey" json:"idempotencyKey"`
	// 来源 web/channel
	Source string `extensions:"x-order=C" form:"source" json:"source"`
	// 状态
	//  * `queued` - 排队中
	//  * `running` - 执行中
	//  * `succeeded` - 已完成
	//  * `failed` - 已失败
	//  * `cancelled` - 已取消
	//  * `interrupted` - 已中断
	Status convo.TurnStatus `extensions:"x-order=D" form:"status" json:"status" swaggertype:"string"`
	// 归属用户
	OwnerID string `extensions:"x-order=E" form:"ownerId" json:"ownerId"`
}

func (spec *ConvoChatTurnSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "session_id", spec.SessionID, false)
	q, _ = siftEqual(q, "idempotency_key", spec.IdempotencyKey, false)
	q, _ = siftEqual(q, "source", spec.Source, false)
	q, _ = siftEqual(q, "status", spec.Status, false)
	q, _ = siftOID(q, "owner_id", spec.OwnerID, false)

	return q
}

type ConvoTurnEventSpec struct {
	PageSpec
	ModelSpec

	// 轮次编号
	TurnID string `extensions:"x-order=A" form:"turnId" json:"turnId"`
	// 轮内序号
	Seq int `extensions:"x-order=B" form:"seq" json:"seq"`
}

func (spec *ConvoTurnEventSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "turn_id", spec.TurnID, false)
	q, _ = siftEqual(q, "seq", spec.Seq, false)

	return q
}

type ConvoToolRecordSpec struct {
	PageSpec
	ModelSpec

	// 轮次编号
	TurnID string `extensions:"x-order=A" form:"turnId" json:"turnId"`
	// 会话编号
	SessionID string `extensions:"x-order=B" form:"session" json:"session"`
	// 归属用户
	OwnerID string `extensions:"x-order=C" form:"ownerId" json:"ownerId"`
	// 工具调用编号
	CallID string `extensions:"x-order=D" form:"callID" json:"callID"`
	// 工具名
	ToolName string `extensions:"x-order=E" form:"toolName" json:"toolName"`
	// 结果状态
	Status string `extensions:"x-order=F" form:"status" json:"status"`
}

func (spec *ConvoToolRecordSpec) Sift(q *ormQuery) *ormQuery {
	q = spec.ModelSpec.Sift(q)
	q, _ = siftOID(q, "turn_id", spec.TurnID, false)
	q, _ = siftOID(q, "session_id", spec.SessionID, false)
	q, _ = siftOID(q, "owner_id", spec.OwnerID, false)
	q, _ = siftEqual(q, "call_id", spec.CallID, false)
	q, _ = siftEqual(q, "tool_name", spec.ToolName, false)
	q, _ = siftEqual(q, "status", spec.Status, false)

	return q
}

type convoStore struct {
	w *Wrap
}

func (s *convoStore) ListSession(ctx context.Context, spec *ConvoSessionSpec) (data convo.Sessions, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetSession(ctx context.Context, id string) (obj *convo.Session, err error) {
	obj = new(convo.Session)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)

	return
}
func (s *convoStore) UpdateSession(ctx context.Context, id string, in convo.SessionSet) error {
	exist := new(convo.Session)
	if err := dbGetWithPKID(ctx, s.w.db, exist, id); err != nil {
		return err
	}
	exist.SetIsUpdate(true)
	exist.SetWith(in)
	dbMetaUp(ctx, s.w.db, exist)
	return dbUpdate(ctx, s.w.db, exist)
}
func (s *convoStore) DeleteSession(ctx context.Context, id string) error {
	obj := new(convo.Session)
	if err := dbGetWithPKID(ctx, s.w.db, obj, id); err != nil {
		if errorIs(err, ErrNotFound) {
			return nil
		}
		return err
	}
	return s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		if err = dbBeforeDeleteSession(ctx, tx, obj); err != nil {
			return
		}
		err = dbDeleteM(ctx, tx, s.w.db.Schema(), s.w.db.SchemaCrap(), obj)
		return
	})
}

func (s *convoStore) ListMessage(ctx context.Context, spec *ConvoMessageSpec) (data convo.Messages, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetMessage(ctx context.Context, id string) (obj *convo.Message, err error) {
	obj = new(convo.Message)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)
	if err == nil {
		err = s.afterLoadMessage(ctx, obj)
	}
	return
}
func (s *convoStore) CreateMessage(ctx context.Context, in convo.MessageBasic) (obj *convo.Message, err error) {
	err = s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		obj = convo.NewMessageWithBasic(in)
		if err = dbBeforeCreateMessage(ctx, tx, obj); err != nil {
			return
		}
		dbMetaUp(ctx, tx, obj)
		err = dbInsert(ctx, tx, obj)
		return err
	})
	return
}
func (s *convoStore) DeleteMessage(ctx context.Context, id string) error {
	obj := new(convo.Message)
	if err := dbGetWithPKID(ctx, s.w.db, obj, id); err != nil {
		if errorIs(err, ErrNotFound) {
			return nil
		}
		return err
	}
	return s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		if err = dbBeforeDeleteMessage(ctx, tx, obj); err != nil {
			return
		}
		err = dbDeleteM(ctx, tx, s.w.db.Schema(), s.w.db.SchemaCrap(), obj)
		return
	})
}

func (s *convoStore) ListUser(ctx context.Context, spec *ConvoUserSpec) (data convo.Users, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetUser(ctx context.Context, id string) (obj *convo.User, err error) {
	obj, err = GetUser(ctx, s.w.db, id)

	return
}
func (s *convoStore) CreateUser(ctx context.Context, in convo.UserBasic) (obj *convo.User, err error) {
	err = s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		obj = convo.NewUserWithBasic(in)
		if err = dbBeforeCreateUser(ctx, tx, obj); err != nil {
			return
		}
		if obj.Username == "" {
			err = ErrEmptyKey
			return
		}
		dbMetaUp(ctx, tx, obj)
		err = dbInsert(ctx, tx, obj, "username")
		if err == nil {
			err = dbAfterSaveUser(ctx, tx, obj)
		}
		return err
	})
	return
}
func (s *convoStore) UpdateUser(ctx context.Context, id string, in convo.UserSet) error {
	return s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		exist := new(convo.User)
		if err = dbGetWithPKID(ctx, tx, exist, id); err != nil {
			return err
		}
		exist.SetIsUpdate(true)
		exist.SetWith(in)
		dbMetaUp(ctx, tx, exist)
		if err = dbUpdate(ctx, tx, exist); err != nil {
			return err
		}
		return dbAfterSaveUser(ctx, tx, exist)
	})
}
func (s *convoStore) DeleteUser(ctx context.Context, id string) error {
	obj := new(convo.User)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func (s *convoStore) ListThirdUser(ctx context.Context, spec *ConvoThirdUserSpec) (data convo.ThirdUsers, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetThirdUser(ctx context.Context, id string) (obj *convo.ThirdUser, err error) {
	obj = new(convo.ThirdUser)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)

	return
}
func (s *convoStore) DeleteThirdUser(ctx context.Context, id string) error {
	obj := new(convo.ThirdUser)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func (s *convoStore) ListMemory(ctx context.Context, spec *ConvoMemorySpec) (data convo.Memories, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetMemory(ctx context.Context, id string) (obj *convo.Memory, err error) {
	obj = new(convo.Memory)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)
	if err == nil {
		err = s.afterLoadMemory(ctx, obj)
	}
	return
}
func (s *convoStore) CreateMemory(ctx context.Context, in convo.MemoryBasic) (obj *convo.Memory, err error) {
	err = s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		obj = convo.NewMemoryWithBasic(in)
		if err = dbBeforeCreateMemory(ctx, tx, obj); err != nil {
			return
		}
		dbMetaUp(ctx, tx, obj)
		err = dbInsert(ctx, tx, obj)
		return err
	})
	if err == nil {
		err = s.afterCreatedMemory(ctx, obj)
	}
	return
}
func (s *convoStore) UpdateMemory(ctx context.Context, id string, in convo.MemorySet) error {
	return s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		exist := new(convo.Memory)
		if err = dbGetWithPKID(ctx, tx, exist, id); err != nil {
			return err
		}
		exist.SetIsUpdate(true)
		exist.SetWith(in)
		if err = dbBeforeUpdateMemory(ctx, tx, exist); err != nil {
			return err
		}
		dbMetaUp(ctx, tx, exist)
		return dbUpdate(ctx, tx, exist)
	})
}
func (s *convoStore) DeleteMemory(ctx context.Context, id string) error {
	obj := new(convo.Memory)
	if err := dbGetWithPKID(ctx, s.w.db, obj, id); err != nil {
		if errorIs(err, ErrNotFound) {
			return nil
		}
		return err
	}
	return s.w.db.RunInTx(ctx, nil, func(ctx context.Context, tx pgTx) (err error) {
		if err = dbBeforeDeleteMemory(ctx, tx, obj); err != nil {
			return
		}
		err = dbDeleteM(ctx, tx, s.w.db.Schema(), s.w.db.SchemaCrap(), obj)
		return
	})
}

func (s *convoStore) ListUsageRecord(ctx context.Context, spec *ConvoUsageRecordSpec) (data convo.UsageRecords, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetUsageRecord(ctx context.Context, id string) (obj *convo.UsageRecord, err error) {
	obj = new(convo.UsageRecord)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)

	return
}
func (s *convoStore) CreateUsageRecord(ctx context.Context, in convo.UsageRecordBasic) (obj *convo.UsageRecord, err error) {
	obj = convo.NewUsageRecordWithBasic(in)
	dbMetaUp(ctx, s.w.db, obj)
	err = dbInsert(ctx, s.w.db, obj)
	return
}
func (s *convoStore) DeleteUsageRecord(ctx context.Context, id string) error {
	obj := new(convo.UsageRecord)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func (s *convoStore) ListChatTurn(ctx context.Context, spec *ConvoChatTurnSpec) (data convo.ChatTurns, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetChatTurn(ctx context.Context, id string) (obj *convo.ChatTurn, err error) {
	obj = new(convo.ChatTurn)
	if err = dbGetWith(ctx, s.w.db, obj, "idempotency_key", "=", id); err != nil && obj.SetID(id) {
		err = dbGetWithPK(ctx, s.w.db, obj)
	}

	return
}
func (s *convoStore) CreateChatTurn(ctx context.Context, in convo.ChatTurnBasic) (obj *convo.ChatTurn, err error) {
	obj = convo.NewChatTurnWithBasic(in)
	if obj.IdempotencyKey == "" {
		err = ErrEmptyKey
		return
	}
	dbMetaUp(ctx, s.w.db, obj)
	err = dbInsert(ctx, s.w.db, obj, "idempotency_key")
	return
}
func (s *convoStore) UpdateChatTurn(ctx context.Context, id string, in convo.ChatTurnSet) error {
	exist := new(convo.ChatTurn)
	if err := dbGetWithPKID(ctx, s.w.db, exist, id); err != nil {
		return err
	}
	exist.SetIsUpdate(true)
	exist.SetWith(in)
	dbMetaUp(ctx, s.w.db, exist)
	return dbUpdate(ctx, s.w.db, exist)
}
func (s *convoStore) DeleteChatTurn(ctx context.Context, id string) error {
	obj := new(convo.ChatTurn)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func (s *convoStore) ListTurnEvent(ctx context.Context, spec *ConvoTurnEventSpec) (data convo.TurnEvents, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetTurnEvent(ctx context.Context, id string) (obj *convo.TurnEvent, err error) {
	obj = new(convo.TurnEvent)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)

	return
}
func (s *convoStore) CreateTurnEvent(ctx context.Context, in convo.TurnEventBasic) (obj *convo.TurnEvent, err error) {
	obj = convo.NewTurnEventWithBasic(in)
	dbMetaUp(ctx, s.w.db, obj)
	err = dbInsert(ctx, s.w.db, obj)
	return
}
func (s *convoStore) UpdateTurnEvent(ctx context.Context, id string, in convo.TurnEventSet) error {
	exist := new(convo.TurnEvent)
	if err := dbGetWithPKID(ctx, s.w.db, exist, id); err != nil {
		return err
	}
	exist.SetIsUpdate(true)
	exist.SetWith(in)
	dbMetaUp(ctx, s.w.db, exist)
	return dbUpdate(ctx, s.w.db, exist)
}
func (s *convoStore) DeleteTurnEvent(ctx context.Context, id string) error {
	obj := new(convo.TurnEvent)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func (s *convoStore) ListToolRecord(ctx context.Context, spec *ConvoToolRecordSpec) (data convo.ToolRecords, total int, err error) {
	total, err = s.w.db.ListModel(ctx, spec, &data)
	return
}
func (s *convoStore) GetToolRecord(ctx context.Context, id string) (obj *convo.ToolRecord, err error) {
	obj = new(convo.ToolRecord)
	err = dbGetWithPKID(ctx, s.w.db, obj, id)

	return
}
func (s *convoStore) CreateToolRecord(ctx context.Context, in convo.ToolRecordBasic) (obj *convo.ToolRecord, err error) {
	obj = convo.NewToolRecordWithBasic(in)
	dbMetaUp(ctx, s.w.db, obj)
	err = dbInsert(ctx, s.w.db, obj)
	return
}
func (s *convoStore) UpdateToolRecord(ctx context.Context, id string, in convo.ToolRecordSet) error {
	exist := new(convo.ToolRecord)
	if err := dbGetWithPKID(ctx, s.w.db, exist, id); err != nil {
		return err
	}
	exist.SetIsUpdate(true)
	exist.SetWith(in)
	dbMetaUp(ctx, s.w.db, exist)
	return dbUpdate(ctx, s.w.db, exist)
}
func (s *convoStore) DeleteToolRecord(ctx context.Context, id string) error {
	obj := new(convo.ToolRecord)
	return s.w.db.DeleteModel(ctx, obj, id)
}

func GetUser(ctx context.Context, db ormDB, id string, cols ...string) (obj *convo.User, err error) {
	obj = new(convo.User)
	if err = dbGetWith(ctx, db, obj, "username", "ILIKE", id, cols...); err != nil && obj.SetID(id) {
		err = dbGetWithPK(ctx, db, obj, cols...)
	}
	return
}
