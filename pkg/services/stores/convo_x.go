package stores

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/spf13/cast"

	"github.com/cupogo/andvari/models/oid"
	"github.com/liut/morign/pkg/models/convo"
	"github.com/liut/morign/pkg/models/corpus"
	"github.com/liut/morign/pkg/models/mcps"
	"github.com/liut/morign/pkg/settings"
)

// ConvoStoreX is the conversation storage extension interface
type ConvoStoreX interface {
	SaveSession(ctx context.Context, sess *convo.Session) error
	SaveUser(ctx context.Context, ub convo.UserBasic, id string) error
	SyncUserFromOAuth(ctx context.Context, user IUser) error
	GetUserWith(ctx context.Context, uid string) (*ConvoUser, error)

	GetMyMemoryWithKey(ctx context.Context, key string) (*convo.Memory, error)
	ListMyMomory(ctx context.Context, spec *ConvoMemorySpec) (convo.Memories, error)
	MatchMemories(ctx context.Context, ms MatchSpec) (data convo.Memories, err error)
	SyncEmbeddingMemories(ctx context.Context, spec *ConvoMemorySpec) error

	InvokerForMemoryList() mcps.Invoker
	InvokerForMemoryRecall() mcps.Invoker
	InvokerForMemoryStore() mcps.Invoker
	InvokerForMemoryForget() mcps.Invoker

	CreateTurn(ctx context.Context, in convo.ChatTurnBasic) (*convo.ChatTurn, error)
	GetTurnByIdempotencyKey(ctx context.Context, key string) (*convo.ChatTurn, error)
	UpdateTurnStatus(ctx context.Context, id string, status convo.TurnStatus, result string) error
	ReclaimInterruptedTurns(ctx context.Context) (int, error)
	ClaimNextTurn(ctx context.Context) (*convo.ChatTurn, error)
	MarkTurnCancelled(ctx context.Context, id string) (bool, error)
	ListSessionTurns(ctx context.Context, sessionID string, since string) ([]*convo.ChatTurn, error)

	AppendTurnEvents(ctx context.Context, events []convo.TurnEventBasic) error
	ListTurnEvents(ctx context.Context, turnID string, afterSeq, limit int) ([]*convo.TurnEvent, error)
	DeleteTerminalTurnEventsBefore(ctx context.Context, before time.Time) (int, error)

	SpillToolResult(ctx context.Context, in convo.ToolRecordSpill) (string, error)
	UpsertToolRecord(ctx context.Context, in convo.ToolRecordSpill) error
	ReadToolRecord(ctx context.Context, id string, offset, limit int) (string, int, error)
	InvokerForToolResultRead() mcps.Invoker
}

const defaultMemoryLimit = 5
const maxMemoryLimit = 100
const defaultMemoryPageLimit = 20

// ErrForbidden 请求者无权访问目标对象。
var ErrForbidden = errors.New("forbidden")

// restrictedToOwner 报告归属收窄是否作用于当前请求：存在登录身份且请求者不是 keeper。
// 无登录上下文的内部调用（向量同步、CLI）保持跨用户遍历。
func restrictedToOwner(ctx context.Context) bool {
	_, ok := UserFromContext(ctx)
	return ok && !IsKeeper(ctx)
}

// ownerIDFromContext 返回登录用户的归属编号；无登录身份或编号非法时返回 false。
func ownerIDFromContext(ctx context.Context) (oid.OID, bool) {
	user, ok := UserFromContext(ctx)
	if !ok {
		return oid.ZeroID, false
	}
	id := oid.Cast(user.OID)
	if !id.Valid() {
		return oid.ZeroID, false
	}
	return id, true
}

// ownerAllowed 判断给定归属是否对请求者放行；未收窄时一律放行。
func ownerAllowed(ctx context.Context, owner oid.OID) bool {
	if !restrictedToOwner(ctx) {
		return true
	}
	id, ok := ownerIDFromContext(ctx)
	return ok && owner == id
}

// SaveSession saves the session to database
func (s *convoStore) SaveSession(ctx context.Context, obj *convo.Session) error {
	if !obj.IsZeroID() {
		exist := new(convo.Session)
		if err := dbGetWithPKID(ctx, s.w.db, exist, obj.ID); err == nil {
			exist.SetIsUpdate(true)
			exist.SetWith(convo.SessionSet{
				MessageCount: &obj.MessageCount,
				Channel:      &obj.Channel,
			})
			dbMetaUp(ctx, s.w.db, exist)
			return dbUpdate(ctx, s.w.db, obj)
		}
	}
	dbMetaUp(ctx, s.w.db, obj)
	// 归属由登录身份决定：删除会话按归属校验，插入时必须落上归属。
	if id, ok := ownerIDFromContext(ctx); ok {
		obj.OwnerID = id
	}
	return dbInsert(ctx, s.w.db, obj)
}

func (s *convoStore) GetUserWith(ctx context.Context, uid string) (*ConvoUser, error) {
	user, err := s.GetUser(ctx, uid)
	if err == nil {
		return user, nil
	}
	if errors.Is(err, ErrNoRows) || errors.Is(err, ErrNotFound) {
		user = new(convo.User)
		err = s.w.db.NewSelect().Model(user).
			Where("meta->>'wecomUID' = ?", uid).Limit(1).
			Scan(ctx)
		if err == nil {
			logger().Info("got user with mismatch uid", "uid", uid, "name", user.Username)
			return user, nil
		}
	}

	logger().Info("get user fail", "uid", uid, "err", err)

	return nil, err
}

// SaveUser saves or updates user information
func (s *convoStore) SaveUser(ctx context.Context, in convo.UserBasic, id string) error {
	// 根据 username 查询用户是否存在
	existing := new(convo.User)
	err := dbGetWithUnique(ctx, s.w.db, existing, "username", in.Username)
	if err == nil {
		// 用户存在，更新
		up := convo.UserSet{
			Nickname:   &in.Nickname,
			AvatarPath: &in.AvatarPath,
			Email:      &in.Email,
			Phone:      &in.Phone,
		}
		up.MetaDiff = in.MetaDiff
		if err = s.UpdateUser(ctx, existing.StringID(), up); err != nil {
			logger().Info("update user fail", "err", err, "id", existing.ID)
			return err
		}
		return nil
	}

	if errors.Is(err, ErrNoRows) || errors.Is(err, ErrNotFound) {
		in.MetaAddKVs("oid", id)
		var obj *ConvoUser
		if obj, err = s.CreateUser(ctx, in); err != nil {
			logger().Info("create user fail", "err", err)
		} else {
			logger().Info("create user ok", "id", obj.ID, "input.id", id)
		}
	}

	return err
}

func dbBeforeCreateUser(ctx context.Context, db ormDB, obj *convo.User) error {
	if id, ok := obj.Meta.Get("oid"); ok {
		if obj.SetID(id) {
			obj.MetaUnset("oid")
		}
	}
	return nil
}

func dbAfterSaveUser(ctx context.Context, db ormDB, obj *convo.User) error {
	if wuid := obj.Meta.GetStr(WecomUID); len(wuid) > 0 {
		tub := convo.ThirdUserBasic{OwnerID: obj.ID}
		tub.MetaAddKVs("username", obj.Username)
		tu := convo.NewThirdUserWithBasic(tub)
		tu.SetID(WecomHead + wuid)
		if err := dbInsert(ctx, db, tu, "id", "meta", "owner_id"); err != nil {
			return err
		}
	}
	return nil
}
func (s *convoStore) SyncUserFromOAuth(ctx context.Context, user IUser) error {
	cub := convo.UserBasic{
		Username:   user.GetUID(),
		Nickname:   user.GetName(),
		AvatarPath: user.GetAvatar(),
		Email:      user.GetEmail(),
		Phone:      user.GetPhone(),
	}
	if wuid := WecomUIDFromContext(ctx); len(wuid) > 0 {
		logger().Info("got wecomUID", "uid", wuid)
		cub.MetaAddKVs(WecomUID, wuid)
	}
	id := user.GetOID()
	if err := s.SaveUser(ctx, cub, id); err != nil {
		logger().Info("save user failed", "err", err,
			"oid", id, "uid", user.GetUID())
		return err
	}
	return nil
}

func (s *convoStore) GetMyMemoryWithKey(ctx context.Context, key string) (*convo.Memory, error) {
	user, uok := UserFromContext(ctx)
	if !uok {
		return nil, errors.New("need login")
	}
	ownerID := oid.Cast(user.OID)
	obj := new(convo.Memory)
	err := dbGet(ctx, s.w.db, obj, "owner_id = ? AND key iLIKE ?", ownerID, key)

	if err != nil {
		return nil, err
	}

	return obj, nil
}

// afterCreatedMemory generates vector after memory creation
// Uses the same DocVector table as CobDocument
func (s *convoStore) afterCreatedMemory(ctx context.Context, obj *convo.Memory) error {
	subject := obj.GetSubject()
	dvb := corpus.DocVectorBasic{
		DocID:   obj.ID,
		Subject: subject,
	}
	vec, err := GetEmbedding(ctx, dvb.Subject)
	if err != nil {
		return err
	}
	if len(vec) > 0 {
		dvb.Vector = vec
	}

	_, err = s.w.Corpus().CreateDocVector(ctx, dvb)
	if err != nil {
		logger().Info("create memory vector fail", "dvb", &dvb, "err", err)
		return err
	}
	return nil
}

func (spec *ConvoMemorySpec) SiftX(ctx context.Context, q *ormQuery) *ormQuery {
	if !spec.IsFull {
		q.ExcludeColumn("content")
	}
	if !spec.applyOwnerScope(ctx) {
		return q.Where("FALSE")
	}
	if len(spec.Sort) == 0 {
		spec.Sort = "created DESC"
	}
	return q
}

// applyOwnerScope 按请求者身份收窄列表归属并补齐分页默认值。
// 返回 false 表示登录身份非法，列表应为空。
func (spec *ConvoMemorySpec) applyOwnerScope(ctx context.Context) bool {
	if _, ok := UserFromContext(ctx); ok && spec.Limit == 0 {
		spec.Limit = defaultMemoryPageLimit
	}
	switch {
	case restrictedToOwner(ctx):
		// 普通用户：忽略入参，强制按本人归属
		id, ok := ownerIDFromContext(ctx)
		if !ok {
			return false
		}
		spec.OwnerID = id.String()
	case IsKeeper(ctx) && spec.OwnerID == "" && spec.IsOwner:
		// keeper：ownerID 优先，其次 own=true 只看自己，都不传为全站
		id, ok := ownerIDFromContext(ctx)
		if !ok {
			return false
		}
		spec.OwnerID = id.String()
	}
	return true
}

func (s *convoStore) ListMyMomory(ctx context.Context, spec *ConvoMemorySpec) (convo.Memories, error) {
	user, uok := UserFromContext(ctx)
	if !uok {
		return nil, errors.New("need login")
	}
	spec.OwnerID = user.OID
	data, _, err := s.ListMemory(ctx, spec)
	return data, err
}

// MatchMemories matches memories using vector similarity.
// 回查走 ConvoMemorySpec.SiftX，归属收窄与列表路径共用同一规则。
func (s *convoStore) MatchMemories(ctx context.Context, ms MatchSpec) (data convo.Memories, err error) {
	ms.setDefaults()

	// Get embedding for the query
	vec, err := GetEmbedding(ctx, ms.Query)
	if err != nil {
		logger().Info("GetEmbedding fail", "err", err)
		return
	}

	// Match vectors
	var ps corpus.DocMatches
	ps, err = s.w.Corpus().MatchVectorWith(ctx, vec, ms.Threshold, ms.Limit)
	if err != nil || len(ps) == 0 {
		logger().Info("no match memories", "query", ms.Query)
		return
	}

	logger().Info("matched memories", "count", len(ps))

	// Load decay metadata for composite re-ranking
	memoryIDs := ps.DocumentIDs()
	decayMetas, loadErr := s.loadDecayMetas(ctx, memoryIDs)
	if loadErr != nil {
		logger().Info("load decay metas fail", "err", loadErr)
	}

	if len(decayMetas) > 0 {
		// Re-rank by composite score
		type scoredID struct {
			id    oid.OID
			score float64
		}
		metaByID := make(map[oid.OID]convo.MemoryDecayMeta, len(decayMetas))
		for _, m := range decayMetas {
			metaByID[m.ID] = m
		}

		scored := make([]scoredID, 0, len(ps))
		for _, m := range ps {
			meta, ok := metaByID[m.DocID]
			if !ok {
				scored = append(scored, scoredID{id: m.DocID, score: float64(m.Similarity)})
				continue
			}
			r := convo.CalcRetention(meta.LastAccessedAt, meta.DecayRate)
			fm := convo.ForgottenMultiplier(r, settings.Current.MemoryForgetThreshold)
			scored = append(scored, scoredID{id: m.DocID, score: float64(m.Similarity) * r * fm})
		}

		sort.Slice(scored, func(i, j int) bool { return scored[i].score > scored[j].score })

		limit := ms.Limit
		if limit > len(scored) {
			limit = len(scored)
		}
		topIDs := make(oid.OIDs, limit)
		for i := 0; i < limit; i++ {
			topIDs[i] = scored[i].id
		}

		spec := &ConvoMemorySpec{IsFull: true}
		spec.IDs = topIDs
		err = queryList(ctx, s.w.db, spec, &data).Scan(ctx)
	} else {
		// Fallback: fetch by original vector order
		spec := &ConvoMemorySpec{IsFull: true}
		spec.IDs = ps.DocumentIDs()
		err = queryList(ctx, s.w.db, spec, &data).Scan(ctx)
	}
	if err != nil {
		logger().Info("list memories fail", "err", err)
	}
	return
}

// SyncEmbeddingMemories generates vectors for all memories
func (s *convoStore) SyncEmbeddingMemories(ctx context.Context, spec *ConvoMemorySpec) error {
	spec.IsFull = true
	data, _, err := s.ListMemory(ctx, spec)
	if err != nil {
		return err
	}

	for _, mem := range data {
		subject := mem.GetSubject()
		vec, err := GetEmbedding(ctx, subject)
		if err != nil {
			return err
		}

		exist := new(corpus.DocVector)
		err = dbGetWithUnique(ctx, s.w.db, exist, "doc_id", mem.ID)
		if err == nil {
			exist.SetWith(corpus.DocVectorSet{
				Subject: &subject,
				Vector:  &vec,
			})
			if err = dbUpdate(ctx, s.w.db, exist); err != nil {
				return err
			}
		} else {
			dv := corpus.NewDocVectorWithBasic(corpus.DocVectorBasic{
				DocID:   mem.ID,
				Subject: subject,
				Vector:  vec,
			})
			if err = dbInsert(ctx, s.w.db, dv); err != nil {
				return err
			}
		}
	}
	return nil
}

// InvokerForMemoryList returns an invoker for listing memories
func (s *convoStore) InvokerForMemoryList() mcps.Invoker {
	return func(ctx context.Context, args map[string]any) (map[string]any, error) {

		limit := defaultMemoryLimit
		if l := cast.ToInt(args["limit"]); l > 0 {
			limit = l
			if limit > maxMemoryLimit {
				limit = maxMemoryLimit
			}
		}

		spec := &ConvoMemorySpec{
			Cate: cast.ToString(args["category"]),
		}
		spec.Limit = limit
		spec.Sort = "id desc"

		includeContent := true
		if v, ok := args["include_content"]; ok {
			if ic, err := cast.ToBoolE(v); err == nil {
				includeContent = ic
			}
		}
		spec.IsFull = includeContent

		// Support tier filtering
		if tier, ok := args["tier"]; ok {
			spec.Tier = cast.ToString(tier)
		}

		data, err := s.ListMyMomory(ctx, spec)
		if err != nil {
			return mcps.BuildToolErrorResult(err.Error()), nil
		}

		logger().Debug("invoke memory list", "args", args, "ic", includeContent)

		var results []map[string]any
		for _, m := range data {
			item := map[string]any{
				"key":      m.Key,
				"category": m.Cate,
				"tier":     m.Tier,
			}
			if includeContent {
				item["content"] = m.Content
			}
			results = append(results, item)
		}

		return mcps.BuildToolSuccessResult(results), nil
	}
}

// InvokerForMemoryRecall returns an invoker for searching memories
func (s *convoStore) InvokerForMemoryRecall() mcps.Invoker {
	return func(ctx context.Context, args map[string]any) (map[string]any, error) {
		query := cast.ToString(args["query"])
		if query == "" {
			return mcps.BuildToolErrorResult("missing required argument: query"), nil
		}

		limit := defaultMemoryLimit
		if l := cast.ToInt(args["limit"]); l > 0 {
			limit = min(l, maxMemoryLimit)
		}

		// Use vector-based matching
		data, err := s.MatchMemories(ctx, MatchSpec{
			Query: query,
			Limit: limit,
		})
		if err != nil {
			return mcps.BuildToolErrorResult(err.Error()), nil
		}

		if len(data) == 0 {
			return mcps.BuildToolSuccessResult("No matching memories found"), nil
		}

		var results []map[string]any
		for _, m := range data {
			results = append(results, map[string]any{
				"date":     m.GetUpdated().Format(time.DateOnly),
				"key":      m.Key,
				"category": m.Cate,
				"content":  m.Content,
				"tier":     m.Tier,
			})
		}

		// Reinforce accessed memories (best-effort, don't block results)
		for _, m := range data {
			s.reinforceMemory(ctx, m)
		}

		return mcps.BuildToolSuccessResult(results), nil
	}
}

// InvokerForMemoryStore returns an invoker for storing a memory
func (s *convoStore) InvokerForMemoryStore() mcps.Invoker {
	return func(ctx context.Context, args map[string]any) (map[string]any, error) {
		user, uok := UserFromContext(ctx)
		if !uok {
			return nil, errors.New("need login")
		}
		key := cast.ToString(args["key"])
		if key == "" {
			return mcps.BuildToolErrorResult("missing required argument: key"), nil
		}

		content := cast.ToString(args["content"])
		if content == "" {
			return mcps.BuildToolErrorResult("missing required argument: content"), nil
		}

		category := cast.ToString(args["category"])
		if category == "" {
			category = "custom"
		}

		// Try to get existing memory by key
		existing, err := s.GetMyMemoryWithKey(ctx, key)
		if err == nil {
			// Update existing
			existing.SetIsUpdate(true)
			existing.SetWith(convo.MemorySet{
				Cate:    &category,
				Content: &content,
			})
			dbMetaUp(ctx, s.w.db, existing)
			if err := dbUpdate(ctx, s.w.db, existing); err != nil {
				return mcps.BuildToolErrorResult(err.Error()), nil
			}
			return mcps.BuildToolSuccessResult(map[string]any{
				"action":   "updated",
				"key":      key,
				"category": category,
			}), nil
		}

		// Create new with tier routing
		importanceScore := convo.EvaluateImportance(content)
		tier := convo.RouteTier(importanceScore,
			settings.Current.MemoryLongTermThreshold,
			settings.Current.MemoryShortTermThreshold)
		dr := convo.TierDecayRate(tier)
		now := time.Now()

		mb := convo.MemoryBasic{
			Key:             key,
			Cate:            category,
			Content:         content,
			Tier:            tier,
			ImportanceScore: importanceScore,
			DecayRate:       dr,
			LastAccessedAt:  now,
		}
		mb.SetOwnerID(user.OID)
		obj, err := s.CreateMemory(ctx, mb)
		if err != nil {
			return mcps.BuildToolErrorResult(err.Error()), nil
		}

		return mcps.BuildToolSuccessResult(map[string]any{
			"action":     "created",
			"key":        key,
			"category":   category,
			"memory_id":  obj.StringID(),
			"tier":       tier,
			"importance": importanceScore,
		}), nil
	}
}

// InvokerForMemoryForget returns an invoker for deleting a memory
func (s *convoStore) InvokerForMemoryForget() mcps.Invoker {
	return func(ctx context.Context, args map[string]any) (map[string]any, error) {
		key := cast.ToString(args["key"])
		if key == "" {
			return mcps.BuildToolErrorResult("missing required argument: key"), nil
		}

		// Try to get memory by key
		existing, err := s.GetMyMemoryWithKey(ctx, key)
		if err != nil {
			return mcps.BuildToolSuccessResult(map[string]any{
				"action": "not_found",
				"key":    key,
			}), nil
		}

		if err := s.DeleteMemory(ctx, existing.StringID()); err != nil {
			return mcps.BuildToolErrorResult(err.Error()), nil
		}

		return mcps.BuildToolSuccessResult(map[string]any{
			"action": "deleted",
			"key":    key,
		}), nil
	}
}

// loadDecayMetas loads decay metadata for a set of memory IDs.
func (s *convoStore) loadDecayMetas(ctx context.Context, ids oid.OIDs) ([]convo.MemoryDecayMeta, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var metas []convo.MemoryDecayMeta
	err := s.w.db.NewSelect().
		Table("convo_memory").
		Column("id", "tier", "decay_rate", "last_accessed_at").
		Where("id IN (?)", pgList(ids)).
		Scan(ctx, &metas)
	if err != nil {
		logger().Info("load decay metas fail", "err", err, "ids", ids)
		return nil, err
	}
	return metas, nil
}

// reinforceMemory updates access stats and checks tier promotion for a recalled memory.
func (s *convoStore) reinforceMemory(ctx context.Context, m convo.Memory) {
	now := time.Now()
	accessCount := m.AccessCount + 1

	// Check tier promotion
	ms := convo.MemorySet{
		LastAccessedAt: &now,
		AccessCount:    &accessCount,
	}
	newTier := convo.PromoteTier(m.Tier, accessCount,
		settings.Current.MemoryPromoteW2S,
		settings.Current.MemoryPromoteS2L)
	if newTier != "" {
		decayRate := convo.TierDecayRate(newTier)
		ms.Tier = &newTier
		ms.DecayRate = &decayRate
	}

	m.SetIsUpdate(true)
	m.SetWith(ms)
	dbMetaUp(ctx, s.w.db, &m)
	if err := dbUpdate(ctx, s.w.db, &m); err != nil {
		logger().Info("reinforce memory fail", "id", m.ID, "err", err)
	}
}

// dbBeforeCreateMemory 由登录身份决定归属，请求体指定的归属不生效。
func dbBeforeCreateMemory(ctx context.Context, db ormDB, obj *convo.Memory) error {
	if id, ok := ownerIDFromContext(ctx); ok {
		obj.SetOwnerID(id)
	}
	return nil
}

// dbBeforeUpdateMemory 拒绝非本人且非 keeper 的修订。
func dbBeforeUpdateMemory(ctx context.Context, db ormDB, obj *convo.Memory) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	return nil
}

// dbBeforeDeleteMemory 拒绝非本人且非 keeper 的删除，放行后清理该记忆的向量。
func dbBeforeDeleteMemory(ctx context.Context, db ormDB, obj *convo.Memory) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	if _, err := db.NewDelete().Model((*corpus.DocVector)(nil)).
		Where("doc_id = ?", obj.ID).Exec(ctx); err != nil {
		logger().Info("delete memory vector fail", "id", obj.ID, "err", err)
	}
	return nil
}

// afterLoadMemory 拒绝非本人且非 keeper 的详情访问。
func (s *convoStore) afterLoadMemory(ctx context.Context, obj *convo.Memory) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	return nil
}

// turnIDKey 轮次编号在上下文中的键。
type turnIDKey struct{}

// ContextWithTurnID 把轮次编号写入上下文，供下游写入路径取用。
func ContextWithTurnID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, turnIDKey{}, id)
}

// TurnIDFromContext 读取上下文中的轮次编号。
func TurnIDFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(turnIDKey{}).(string)
	return id, ok && id != ""
}

// CreateTurn 创建聊天轮次。幂等键唯一约束冲突时返回 ErrDuplicate，
// 调用方据此判定「同一请求已经在执行」，而不是执行第二次。
//
// 生成的 CreateChatTurn 走 ON CONFLICT DO UPDATE（同键 upsert），不暴露冲突；
// 这里直接普通插入，让唯一约束在数据库层挡住并发同键。
func (s *convoStore) CreateTurn(ctx context.Context, in convo.ChatTurnBasic) (*convo.ChatTurn, error) {
	if in.IdempotencyKey == "" {
		return nil, ErrEmptyKey
	}
	obj := convo.NewChatTurnWithBasic(in)
	dbMetaUp(ctx, s.w.db, obj)
	if err := dbInsert(ctx, s.w.db, obj); err != nil {
		if isDuplicateKey(err) {
			return nil, ErrDuplicate
		}
		return nil, err
	}
	return obj, nil
}

// GetTurnByIdempotencyKey 按幂等键查询轮次。
func (s *convoStore) GetTurnByIdempotencyKey(ctx context.Context, key string) (*convo.ChatTurn, error) {
	obj := new(convo.ChatTurn)
	if err := dbGetWithUnique(ctx, s.w.db, obj, "idempotency_key", key); err != nil {
		return nil, err
	}
	return obj, nil
}

// UpdateTurnStatus 更新轮次状态与最终结果。
func (s *convoStore) UpdateTurnStatus(ctx context.Context, id string, status convo.TurnStatus, result string) error {
	return s.UpdateChatTurn(ctx, id, convo.ChatTurnSet{Status: &status, Result: &result})
}

// ReclaimInterruptedTurns 把上一进程遗留的非终态轮次标记为中断，返回处理条数。
// 中断轮次不自动重放：已发生的外部副作用不追溯、不重复执行。
func (s *convoStore) ReclaimInterruptedTurns(ctx context.Context) (int, error) {
	res, err := s.w.db.NewUpdate().Model((*convo.ChatTurn)(nil)).
		Set("status = ?", int64(convo.TurnStatusInterrupted)).
		Where("status = ? OR status = ?", int64(convo.TurnStatusQueued), int64(convo.TurnStatusRunning)).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// isDuplicateKey 判断错误是否为唯一约束冲突（PG SQLSTATE 23505）。
func isDuplicateKey(err error) bool {
	var pgErr PGError
	return errors.As(err, &pgErr) && pgErr.Field('C') == "23505"
}

// ClaimNextTurn 原子领取一条 queued 轮次并置为 running，没有可领取时返回 ErrNotFound。
// 领取排除「同会话已有 running 轮次」的行，让同会话串行在数据库层成立；
// FOR UPDATE SKIP LOCKED 让多领取方互不阻塞、互不重复（样板见 ClaimImportTask）。
func (s *convoStore) ClaimNextTurn(ctx context.Context) (*convo.ChatTurn, error) {
	obj := new(convo.ChatTurn)
	err := s.w.db.NewUpdate().
		Model(obj).
		Set("status = ?", int64(convo.TurnStatusRunning)).
		Where("status = ?", int64(convo.TurnStatusQueued)).
		Where("NOT EXISTS (SELECT 1 FROM ? r WHERE r.session_id = ct.session_id AND r.status = ?)",
			pgIdent(convo.ChatTurnTable), int64(convo.TurnStatusRunning)).
		Where("id = (SELECT id FROM ? WHERE status = ? ORDER BY created, id LIMIT 1 FOR UPDATE SKIP LOCKED)",
			pgIdent(convo.ChatTurnTable), int64(convo.TurnStatusQueued)).
		Returning("*").
		Scan(ctx)
	if err != nil {
		if errors.Is(err, ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return obj, nil
}

// MarkTurnCancelled 仅对仍处 queued 的轮次生效，返回是否命中。
// 条件更新让「取消」与「领取」在并发下最多只有一边成功。
func (s *convoStore) MarkTurnCancelled(ctx context.Context, id string) (bool, error) {
	res, err := s.w.db.NewUpdate().Model((*convo.ChatTurn)(nil)).
		Set("status = ?", int64(convo.TurnStatusCancelled)).
		Where("id = ?", int64(oid.Cast(id))).
		Where("status = ?", int64(convo.TurnStatusQueued)).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListSessionTurns 列出会话轮次，按创建序。不带 since 只回未结束轮次（queued/running）；
// 带 since（轮次 id）回晚于该游标的全部非取消轮次（含终态），
// 供前端发现断线期间完成的轮次。oid 编号随时间单调，id>游标 即「晚于」。
func (s *convoStore) ListSessionTurns(ctx context.Context, sessionID string, since string) ([]*convo.ChatTurn, error) {
	var objs []*convo.ChatTurn
	q := s.w.db.NewSelect().Model(&objs).
		Where("session_id = ?", int64(oid.Cast(sessionID)))
	if since == "" {
		q = q.Where("status IN (?)", pgList([]int64{int64(convo.TurnStatusQueued), int64(convo.TurnStatusRunning)}))
	} else {
		q = q.Where("id > ?", int64(oid.Cast(since))).
			Where("status != ?", int64(convo.TurnStatusCancelled))
	}
	if err := q.OrderExpr("created, id").Scan(ctx); err != nil {
		return nil, err
	}
	return objs, nil
}

// AppendTurnEvents 批量追加轮次事件。seq 由调用方单调分配；
// (turnID, seq) 唯一键冲突属于调用方缺陷，错误原样返回。
func (s *convoStore) AppendTurnEvents(ctx context.Context, events []convo.TurnEventBasic) error {
	if len(events) == 0 {
		return nil
	}
	objs := make([]*convo.TurnEvent, 0, len(events))
	for _, in := range events {
		obj := convo.NewTurnEventWithBasic(in)
		if err := obj.Creating(); err != nil {
			return err
		}
		dbMetaUp(ctx, s.w.db, obj)
		objs = append(objs, obj)
	}
	_, err := s.w.db.NewInsert().Model(&objs).Exec(ctx)
	return err
}

// ListTurnEvents 按游标读取轮次事件：seq > afterSeq，升序，最多 limit 条。
func (s *convoStore) ListTurnEvents(ctx context.Context, turnID string, afterSeq, limit int) ([]*convo.TurnEvent, error) {
	var objs []*convo.TurnEvent
	q := s.w.db.NewSelect().Model(&objs).
		Where("turn_id = ?", int64(oid.Cast(turnID))).
		Where("seq > ?", afterSeq).
		Order("seq")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return objs, nil
}

// DeleteTerminalTurnEventsBefore 删除终态轮次在 before 之前的事件行，返回删除条数。
func (s *convoStore) DeleteTerminalTurnEventsBefore(ctx context.Context, before time.Time) (int, error) {
	res, err := s.w.db.NewDelete().Model((*convo.TurnEvent)(nil)).
		Where("created < ?", before).
		Where("turn_id IN (SELECT id FROM ? WHERE status IN (?))",
			pgIdent(convo.ChatTurnTable),
			pgList([]int64{int64(convo.TurnStatusSucceeded), int64(convo.TurnStatusFailed), int64(convo.TurnStatusCancelled), int64(convo.TurnStatusInterrupted)})).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// dbBeforeDeleteSession 拒绝非本人且非 keeper 的删除，放行后清理会话的附属记录。
// 子表随会话一并消失：走硬删而非 op_affect_delete —— 移动删除会把答案原文留在 trash schema 里。
func dbBeforeDeleteSession(ctx context.Context, db ormDB, obj *convo.Session) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	// 事件行只挂 turn_id，须在轮次消失前按子查询先行删除。
	if _, err := db.NewDelete().Model((*convo.TurnEvent)(nil)).
		Where("turn_id IN (SELECT id FROM ? WHERE session_id = ?)", pgIdent(convo.ChatTurnTable), int64(obj.ID)).
		Exec(ctx); err != nil {
		return err
	}
	for _, m := range []any{(*convo.Message)(nil), (*convo.ToolRecord)(nil), (*convo.ChatTurn)(nil)} {
		if _, err := db.NewDelete().Model(m).Where("session_id = ?", int64(obj.ID)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// dbBeforeUpdateMessage 拒绝非本人且非 keeper 的修订。
func dbBeforeUpdateMessage(ctx context.Context, db ormDB, obj *convo.Message) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	return nil
}

// dbBeforeDeleteMessage 拒绝非本人且非 keeper 的删除。
func dbBeforeDeleteMessage(ctx context.Context, db ormDB, obj *convo.Message) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	return nil
}

// dbBeforeCreateMessage 由登录身份决定归属，请求体指定的归属不生效。
func dbBeforeCreateMessage(ctx context.Context, db ormDB, obj *convo.Message) error {
	if id, ok := ownerIDFromContext(ctx); ok {
		obj.OwnerID = id
	}
	return nil
}

// afterLoadMessage 拒绝非本人且非 keeper 的详情访问。
func (s *convoStore) afterLoadMessage(ctx context.Context, obj *convo.Message) error {
	if !ownerAllowed(ctx, obj.OwnerID) {
		return ErrForbidden
	}
	return nil
}

// SiftX 按请求者身份收窄消息列表：普通用户只看本人，keeper 可按入参过滤。
func (spec *ConvoMessageSpec) SiftX(ctx context.Context, q *ormQuery) *ormQuery {
	if restrictedToOwner(ctx) {
		id, ok := ownerIDFromContext(ctx)
		if !ok {
			return q.Where("FALSE")
		}
		spec.OwnerID = id.String()
	}
	if len(spec.Sort) == 0 {
		spec.Sort = "created DESC"
	}
	return q
}
