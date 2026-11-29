package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"daidai-panel/database"
	"daidai-panel/middleware"
	"daidai-panel/model"
	"daidai-panel/pkg/response"
	"daidai-panel/service"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

const (
	envNormalSortOrder    = 0
	envPinnedSortOrder    = 1
	envPositionStep       = 1000.0
	maxEnvRequestBodySize = 1 << 20
)

type EnvHandler struct{}

func NewEnvHandler() *EnvHandler {
	return &EnvHandler{}
}

func limitEnvRequestBody(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxEnvRequestBodySize)
}

func isRequestBodyTooLarge(err error) bool {
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr)
}

func orderedEnvQuery() *gorm.DB {
	return database.DB.Model(&model.EnvVar{}).
		Order("sort_order DESC, position ASC, created_at ASC, id ASC")
}

func normalizeEnvGroupValue(value string) string {
	return model.NormalizeEnvGroupValue(value)
}

func normalizeEnvGroupsPayload(group string, groups []string) string {
	if len(groups) > 0 {
		return model.JoinEnvGroups(groups)
	}
	return normalizeEnvGroupValue(group)
}

func parseEnvGroupFilter(rawValues ...string) []string {
	return model.SplitEnvGroups(strings.Join(rawValues, ","))
}

// parseEnvNameFilter 解析「变量名筛选」参数，套路与 parseEnvGroupFilter 一致。
// 变量名受 envNamePattern（^[A-Za-z_][A-Za-z0-9_]*$）约束、不可能含逗号，所以逗号分隔在这里是安全的；
// 复用 SplitEnvGroups 只是借它「切分 + 去空白 + 去重」这套通用逻辑，与分组语义无关。
// 🔴 「逗号分隔安全」这个前提只对变量名成立，别把同一套解析扩散到 value / remarks 这类自由文本字段上。
func parseEnvNameFilter(rawValues ...string) []string {
	return model.SplitEnvGroups(strings.Join(rawValues, ","))
}

// applyEnvNameFilters 按变量名做【精确】匹配（不是 keyword 那种 LIKE）：
// 多个变量名之间是 OR（IN），与 keyword / groups / enabled 之间仍是 AND —— 由 GORM 的多次 Where 串成。
// 传了库里不存在的名字时自然筛出空列表，绝不会回落成「不筛」。
func applyEnvNameFilters(query *gorm.DB, names []string) *gorm.DB {
	if len(names) == 0 {
		return query
	}
	return query.Where("name IN ?", names)
}

// applyScriptAccountScope：#187 按账号拆分（conc / desi）时，账号进程拿的是派生脚本令牌，
// 这里按它登记的拆分范围把该变量名下不是分给它的行藏掉，其它变量名不受影响。
// 只读接口里凡是会返回变量值的都要套一层（List、Get、Export、ExportAll、ExportFiles）；
// 按 id 改动单行的接口（Update、Delete、Enable、Disable、MoveToTop、CancelMoveToTop）也套一层，范围外的行与不存在同样回 404。
// by-name 与各个 batch 接口不在此列。
// 用 ID 过滤而不是读出来再剔：分页、总数和 /:id 的 404 都自然是对的。行的值不裁剪（一行拼了多个账号的整行原样返回）。
func applyScriptAccountScope(c *gin.Context, query *gorm.DB) *gorm.DB {
	scope := service.LookupScriptTokenAccountScope(c.GetString("jti"))
	if scope == nil {
		return query
	}
	// 该变量名下一个都没分到（例如账号来自 config.sh）时，这个名字下的行全部看不见
	if len(scope.AllowedIDs) == 0 {
		return query.Where("name <> ?", scope.EnvName)
	}
	return query.Where("(name <> ? OR id IN ?)", scope.EnvName, scope.AllowedIDs)
}

func applyEnvGroupFilters(query *gorm.DB, groups []string) *gorm.DB {
	if len(groups) == 0 {
		return query
	}

	clauses := make([]string, 0, len(groups))
	args := make([]interface{}, 0, len(groups))
	for _, group := range groups {
		clauses = append(clauses, "instr(',' || \"group\" || ',', ?) > 0")
		args = append(args, ","+group+",")
	}
	return query.Where("("+strings.Join(clauses, " OR ")+")", args...)
}

func envGroupValueFromImportItem(item map[string]interface{}) (string, bool) {
	if rawGroups, ok := item["groups"]; ok {
		switch groups := rawGroups.(type) {
		case []interface{}:
			values := make([]string, 0, len(groups))
			for _, value := range groups {
				if text, ok := value.(string); ok {
					values = append(values, text)
				}
			}
			return model.JoinEnvGroups(values), true
		case []string:
			return model.JoinEnvGroups(groups), true
		case string:
			return normalizeEnvGroupValue(groups), true
		}
	}

	group, ok := item["group"].(string)
	normalized := normalizeEnvGroupValue(group)
	return normalized, ok && normalized != ""
}

func nextEnvPosition(tx *gorm.DB, sortOrder int) (float64, error) {
	var last model.EnvVar
	err := tx.Where("sort_order = ?", sortOrder).
		Order("position DESC, id DESC").
		First(&last).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return envPositionStep, nil
		}
		return 0, err
	}
	return last.Position + envPositionStep, nil
}

func appendEnvToSortBucket(tx *gorm.DB, env *model.EnvVar, sortOrder int) error {
	if env == nil {
		return fmt.Errorf("环境变量不存在")
	}

	nextPos, err := nextEnvPosition(tx, sortOrder)
	if err != nil {
		return err
	}

	return tx.Model(env).Updates(map[string]interface{}{
		"sort_order": sortOrder,
		"position":   nextPos,
	}).Error
}

// reorderEnvWithinSortBucket 把 source 挪到同一个置顶桶里 target 的前面（insertAfter 时是后面），再把整桶重编号。
//
// targetID 为 nil 表示移到 source 所在桶的末尾，此时不看 insertAfter。这是对外文档化的契约（apiData.ts「不传 target_id 表示移到本区末尾」），
// APP v1.4.0 起在没有筛选时拖到可见末尾就靠它，由 TestEnvSortWithoutTargetMovesSourceToEndOfItsBucket 钉住，别改语义。
// insertAfter 对应 PUT /envs/sort 的 position:"after"，与 PUT /tasks/sort 同名同义（契约 C4）：网页落在可见列表最后一行时发「插到上一行之后」，
// 不必再靠「target 为空 = 整桶末尾」—— 那样分页 / 筛选下拖到本页底部，会越过所有没显示的项被甩到整桶最后，
// 置顶项也永远拖不到置顶区末尾（落点的下一行必然是普通项，会被当成跨区拦下来，issue #131）。
func reorderEnvWithinSortBucket(tx *gorm.DB, sourceID uint, targetID *uint, insertAfter bool) error {
	var source model.EnvVar
	if err := tx.First(&source, sourceID).Error; err != nil {
		return fmt.Errorf("源环境变量不存在")
	}

	if targetID != nil && *targetID == source.ID {
		return nil
	}

	if targetID != nil {
		var target model.EnvVar
		if err := tx.First(&target, *targetID).Error; err != nil {
			return fmt.Errorf("目标环境变量不存在")
		}
		if target.SortOrder != source.SortOrder {
			return fmt.Errorf("置顶项和普通项请分别排序，需要跨区移动时请使用置顶按钮")
		}
	}

	var siblings []model.EnvVar
	if err := tx.Where("sort_order = ?", source.SortOrder).
		Order("position ASC, created_at ASC, id ASC").
		Find(&siblings).Error; err != nil {
		return err
	}

	filtered := make([]model.EnvVar, 0, len(siblings))
	for _, item := range siblings {
		if item.ID == source.ID {
			continue
		}
		filtered = append(filtered, item)
	}

	insertIndex := len(filtered)
	if targetID != nil {
		insertIndex = -1
		for idx, item := range filtered {
			if item.ID == *targetID {
				insertIndex = idx
				break
			}
		}
		if insertIndex == -1 {
			return fmt.Errorf("目标环境变量不存在")
		}
		if insertAfter {
			insertIndex++
		}
	}

	// 用独立的底层数组拼装，避免 append 回写到 filtered 上把后半段覆盖掉。
	ordered := make([]model.EnvVar, 0, len(filtered)+1)
	ordered = append(ordered, filtered[:insertIndex]...)
	ordered = append(ordered, source)
	ordered = append(ordered, filtered[insertIndex:]...)

	for idx, item := range ordered {
		if err := tx.Model(&model.EnvVar{}).
			Where("id = ?", item.ID).
			Updates(map[string]interface{}{
				"sort_order": source.SortOrder,
				"position":   float64(idx+1) * envPositionStep,
			}).Error; err != nil {
			return err
		}
	}

	return nil
}

func (h *EnvHandler) List(c *gin.Context) {
	keyword := c.Query("keyword")
	// names 同时支持 `names=A,B` 和 `names=A&names=B` 两种写法（QueryArray 已经把重复参数收齐）。
	nameFilters := parseEnvNameFilter(c.QueryArray("names")...)
	groupFilters := parseEnvGroupFilter(append(c.QueryArray("groups"), c.Query("groups"), c.Query("group"))...)
	enabledRaw := c.Query("enabled")
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	allRaw := strings.ToLower(strings.TrimSpace(c.Query("all")))
	wantAll := allRaw == "1" || allRaw == "true" || allRaw == "yes"

	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}

	query := applyScriptAccountScope(c, orderedEnvQuery())

	if keyword != "" {
		like := "%" + keyword + "%"
		query = query.Where("UPPER(name) LIKE UPPER(?) OR UPPER(remarks) LIKE UPPER(?) OR UPPER(value) LIKE UPPER(?) OR UPPER(\"group\") LIKE UPPER(?)", like, like, like, like)
	}
	query = applyEnvNameFilters(query, nameFilters)
	query = applyEnvGroupFilters(query, groupFilters)
	if enabledRaw != "" {
		enabled, err := strconv.ParseBool(enabledRaw)
		if err == nil {
			query = query.Where("enabled = ?", enabled)
		}
	}

	var total int64
	query.Count(&total)

	var envs []model.EnvVar
	if wantAll {
		// 不再做客户端循环分页：服务端一次性返回全部，但仍设置硬上限保护内存。
		const envAllSafeLimit = 5000
		query.Limit(envAllSafeLimit).Find(&envs)
	} else {
		query.Offset((page - 1) * pageSize).Limit(pageSize).Find(&envs)
	}

	data := make([]map[string]interface{}, len(envs))
	for i, e := range envs {
		data[i] = e.ToDict()
	}

	if wantAll {
		response.Paginated(c, data, total, 1, len(data))
		return
	}
	response.Paginated(c, data, total, page, pageSize)
}

func (h *EnvHandler) Create(c *gin.Context) {
	limitEnvRequestBody(c)
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		if isRequestBodyTooLarge(err) {
			response.BadRequest(c, "请求体过大（最大 1MB）")
			return
		}
		response.BadRequest(c, "请求参数错误")
		return
	}

	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		response.BadRequest(c, "请求内容为空")
		return
	}

	type envItem struct {
		Name    string   `json:"name"`
		Value   string   `json:"value"`
		Remarks string   `json:"remarks"`
		Group   string   `json:"group"`
		Groups  []string `json:"groups"`
		// 新建时可以直接标为重要（APP #16）；不传就是 false，请求与以前逐字节一致。不是布尔时整个请求 400。
		Important bool `json:"important"`
	}

	var items []envItem

	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &items); err != nil {
			response.BadRequest(c, "请求参数错误")
			return
		}
	} else {
		var single envItem
		if err := json.Unmarshal(raw, &single); err != nil {
			response.BadRequest(c, "请求参数错误")
			return
		}
		items = []envItem{single}
	}

	if len(items) == 0 {
		response.BadRequest(c, "请求内容为空")
		return
	}

	results := []map[string]interface{}{}
	errors := []string{}
	createdCount := 0

	for i, item := range items {
		if item.Name == "" {
			errors = append(errors, fmt.Sprintf("第 %d 项: 缺少名称", i+1))
			continue
		}
		if !envNamePattern.MatchString(item.Name) {
			errors = append(errors, fmt.Sprintf("第 %d 项: 变量名 '%s' 格式无效", i+1, item.Name))
			continue
		}

		// 青龙风格：新建一律纯 insert。同 name 允许多条（多账号场景），
		// 运行时由 BuildManagedRuntimeEnvMap 按 name 分组再用 & 拼接暴露给脚本。
		// 如果插件需要按 (name, remarks) 原地刷新 token，请走 PUT /envs/:id。
		nextPos, err := nextEnvPosition(database.DB, envNormalSortOrder)
		if err != nil {
			errors = append(errors, fmt.Sprintf("item %d: %s", i+1, err.Error()))
			continue
		}

		env := model.EnvVar{
			Name:      item.Name,
			Value:     item.Value,
			Remarks:   item.Remarks,
			Group:     normalizeEnvGroupsPayload(item.Group, item.Groups),
			Enabled:   true,
			SortOrder: envNormalSortOrder,
			Position:  nextPos,
			Important: item.Important,
		}

		if err := database.DB.Create(&env).Error; err != nil {
			errors = append(errors, fmt.Sprintf("item %d: %s", i+1, err.Error()))
			continue
		}
		results = append(results, env.ToDict())
		createdCount++
	}

	if len(results) == 1 && len(errors) == 0 {
		response.Created(c, gin.H{"message": "创建成功", "data": results[0]})
		return
	}

	payload := gin.H{
		"message": fmt.Sprintf("新增 %d 条", createdCount),
		"data":    results,
		"errors":  errors,
		"created": createdCount,
	}
	if createdCount > 0 {
		response.Created(c, payload)
		return
	}
	response.Success(c, payload)
}

// errEnvUpsertAmbiguous 标记「同名记录不止一条」。这是数据安全防线而不是偷懒：
// 同名多条 = 多账号场景，脚本读到的是合并且转义后的串，整段写回任意一条都会破坏结构。
// 报错让脚本作者立刻发现，静默更新会无声毁掉用户的多账号配置。
var errEnvUpsertAmbiguous = errors.New("env upsert matched multiple rows")

type upsertEnvByNameRequest struct {
	Name    string    `json:"name"`
	Value   *string   `json:"value"`
	Remarks *string   `json:"remarks"`
	Group   *string   `json:"group"`
	Groups  *[]string `json:"groups"`
	Enabled *bool     `json:"enabled"`
}

// UpsertByName 按变量名 upsert，语义与 `ddp env set` 对齐（0 条创建 / 1 条更新 / >1 条报错），
// 消除 CLI 与 HTTP 的分叉，让脚本"跑完更新 Cookie"不必先 GET 找 id 再 PUT。
//
// 注意：POST /envs 的纯 insert 是刻意的青龙兼容行为，不在这里合并。两个入口各司其职。
func (h *EnvHandler) UpsertByName(c *gin.Context) {
	limitEnvRequestBody(c)

	var req upsertEnvByNameRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		if isRequestBodyTooLarge(err) {
			response.BadRequest(c, "请求体过大（最大 1MB）")
			return
		}
		response.BadRequest(c, "请求参数错误")
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		response.BadRequest(c, "变量名不能为空")
		return
	}
	if !envNamePattern.MatchString(name) {
		response.BadRequest(c, "变量名格式无效")
		return
	}

	// remarks 在这里有两个身份：同名多条时的消歧条件，以及创建/更新时写入的值。
	// 与 `ddp env set --remarks` 保持一致。
	remarks := ""
	if req.Remarks != nil {
		remarks = strings.TrimSpace(*req.Remarks)
	}

	var (
		result       model.EnvVar
		created      bool
		matchedCount int
	)

	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var matched []model.EnvVar
		query := tx.Where("name = ?", name)
		if remarks != "" {
			query = query.Where("remarks = ?", remarks)
		}
		if err := query.Order("id ASC").Find(&matched).Error; err != nil {
			return err
		}
		matchedCount = len(matched)

		// 先判分叉再写：这一条返回时事务里还没有任何写操作，保证报错路径零副作用。
		if matchedCount > 1 {
			return errEnvUpsertAmbiguous
		}

		if matchedCount == 0 {
			position, posErr := nextEnvPosition(tx, envNormalSortOrder)
			if posErr != nil {
				return posErr
			}

			env := model.EnvVar{
				Name:      name,
				Remarks:   remarks,
				Enabled:   true,
				SortOrder: envNormalSortOrder,
				Position:  position,
			}
			if req.Value != nil {
				// 逐字节原样写入，不做任何转义：转义只发生在多条同名记录合并成
				// 环境变量时（joinTaskEnvValues），单条记录存的就是原始值。
				env.Value = *req.Value
			}
			if req.Groups != nil {
				env.Group = model.JoinEnvGroups(*req.Groups)
			} else if req.Group != nil {
				env.Group = normalizeEnvGroupValue(*req.Group)
			}
			if req.Enabled != nil {
				env.Enabled = *req.Enabled
			}

			if createErr := tx.Create(&env).Error; createErr != nil {
				return createErr
			}
			if req.Enabled != nil && !*req.Enabled {
				// EnvVar.Enabled 带 `default:true` 标签，GORM 对这类字段可能跳过零值插入。
				// 显式回写一次，保证调用方传的 enabled:false 不被数据库默认值悄悄翻成 true。
				if disableErr := tx.Model(&model.EnvVar{}).Where("id = ?", env.ID).
					Update("enabled", false).Error; disableErr != nil {
					return disableErr
				}
				env.Enabled = false
			}
			result = env
			created = true
			return nil
		}

		existing := matched[0]
		updates := make(map[string]interface{})
		if req.Value != nil && *req.Value != existing.Value {
			updates["value"] = *req.Value
		}
		if req.Remarks != nil && remarks != existing.Remarks {
			updates["remarks"] = remarks
		}
		if req.Groups != nil {
			normalized := model.JoinEnvGroups(*req.Groups)
			if normalized != existing.Group {
				updates["group"] = normalized
			}
		} else if req.Group != nil {
			normalized := normalizeEnvGroupValue(*req.Group)
			if normalized != existing.Group {
				updates["group"] = normalized
			}
		}
		if req.Enabled != nil && *req.Enabled != existing.Enabled {
			updates["enabled"] = *req.Enabled
		}

		if len(updates) > 0 {
			if updateErr := tx.Model(&model.EnvVar{}).Where("id = ?", existing.ID).Updates(updates).Error; updateErr != nil {
				return updateErr
			}
		}

		return tx.First(&result, existing.ID).Error
	})

	if err != nil {
		if errors.Is(err, errEnvUpsertAmbiguous) {
			response.Error(c, http.StatusConflict, fmt.Sprintf(
				"存在 %d 条名为 '%s' 的环境变量（多账号场景），已拒绝写入以免破坏结构。请在请求体中带上 remarks 精确定位，或改用 PUT /envs/:id。",
				matchedCount, name))
			return
		}
		response.InternalError(c, "保存失败")
		return
	}

	if created {
		response.Created(c, gin.H{"message": "创建成功", "data": result.ToDict(), "created": true})
		return
	}
	response.Success(c, gin.H{"message": "更新成功", "data": result.ToDict(), "created": false})
}

type updateEnvRequest struct {
	Name    *string   `json:"name"`
	Value   *string   `json:"value"`
	Remarks *string   `json:"remarks"`
	Group   *string   `json:"group"`
	Groups  *[]string `json:"groups"`
	Enabled *bool     `json:"enabled"`
	// Position 是桶内排序值（越小越靠前；置顶区与普通区各自比较），#131 起允许手填（契约 C5）。
	// 可选：App 的编辑只发 name/value/remarks/group(s)，详情弹层的「标为重要 / 取消重要」只发 important，不传就不动。
	// 拖拽排序会把整桶重编号成 1000/2000/…，手填的值只保证相对顺序。
	// 🔴 与 PUT /envs/sort 请求体里的 position（"before" / "after" 落点）同名不同义，别混用。
	Position *float64 `json:"position"`
	// Important 是「重要」标记（APP #16）：指针，不传不动；false 是合法修改（取消重要）。不是布尔时绑定就 400、什么都不写。
	Important *bool `json:"important"`
}

func (h *EnvHandler) Update(c *gin.Context) {
	envID, _ := strconv.ParseUint(c.Param("id"), 10, 32)

	var env model.EnvVar
	// #187：派生脚本令牌改不到范围外的行，与 GET /:id 同口径回 404（空 body 原样回显整行也就拿不到）；
	// 没有拆分范围的令牌 applyScriptAccountScope 原样返回，行为不变。
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, envID).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}

	var req updateEnvRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	updates := make(map[string]interface{})

	if req.Name != nil {
		newName := strings.TrimSpace(*req.Name)
		if newName == "" {
			response.BadRequest(c, "变量名不能为空")
			return
		}
		if !envNamePattern.MatchString(newName) {
			response.BadRequest(c, "变量名格式无效")
			return
		}
		if newName != env.Name {
			updates["name"] = newName
		}
	}
	if req.Value != nil && *req.Value != env.Value {
		updates["value"] = *req.Value
	}
	if req.Remarks != nil && *req.Remarks != env.Remarks {
		updates["remarks"] = *req.Remarks
	}
	if req.Groups != nil {
		normalized := model.JoinEnvGroups(*req.Groups)
		if normalized != env.Group {
			updates["group"] = normalized
		}
	} else if req.Group != nil {
		normalized := normalizeEnvGroupValue(*req.Group)
		if normalized != env.Group {
			updates["group"] = normalized
		}
	}
	if req.Enabled != nil && *req.Enabled != env.Enabled {
		updates["enabled"] = *req.Enabled
	}
	// 「重要」标记：值变了才写（全部没变时照旧回「未检测到字段变更」）。
	// 网页编辑弹窗没拨开关、App 的编辑请求都不带这个键，所以整体回写不会冲掉别处刚改的标记。
	if req.Important != nil && *req.Important != env.Important {
		updates["important"] = *req.Important
	}
	if req.Position != nil {
		// 排序值必须是有限数。JSON 本身写不出 NaN / Inf（1e999 这类溢出值在上面绑定时就报错了），这里是兜底：
		// 非有限值一旦落库，列表顺序 —— 也就是运行时同名多账号的拼接顺序 —— 会变得不可预期。
		if math.IsNaN(*req.Position) || math.IsInf(*req.Position, 0) {
			response.BadRequest(c, "排序值必须是有限数字")
			return
		}
		if *req.Position != env.Position {
			updates["position"] = *req.Position
		}
	}

	// 青龙风格：(name, remarks) 不再是业务唯一键，同 name + 同 remarks 允许多条，
	// 因此 Update 不需要撞名检测。运行时按 name 分组，顺序由 position 决定。

	if len(updates) == 0 {
		response.Success(c, gin.H{"message": "未检测到字段变更", "data": env.ToDict()})
		return
	}

	if err := database.DB.Model(&env).Updates(updates).Error; err != nil {
		response.InternalError(c, "更新失败")
		return
	}

	database.DB.First(&env, envID)
	response.Success(c, gin.H{"message": "更新成功", "data": env.ToDict()})
}

func (h *EnvHandler) Delete(c *gin.Context) {
	envID, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	// #187：带拆分范围的派生脚本令牌删不到范围外的行，与 GET /:id 同口径回 404。
	// 不存在的 id 对它也回 404，否则「范围外回 404、不存在回 200」会暴露范围外的行存在。
	// 没有拆分范围的令牌不走这段，照旧不管行在不在都回「删除成功」。
	if service.LookupScriptTokenAccountScope(c.GetString("jti")) != nil {
		var env model.EnvVar
		if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, envID).Error; err != nil {
			response.NotFound(c, "环境变量不存在")
			return
		}
	}
	database.DB.Where("id = ?", envID).Delete(&model.EnvVar{})
	response.Success(c, gin.H{"message": "删除成功"})
}

// Get 根据 id 返回单个环境变量详情，便于外部脚本 / OpenAPI 调用方按 id 直接拉取。
func (h *EnvHandler) Get(c *gin.Context) {
	envID, err := strconv.ParseUint(c.Param("id"), 10, 32)
	if err != nil || envID == 0 {
		response.BadRequest(c, "环境变量 ID 无效")
		return
	}

	var env model.EnvVar
	// #187：派生脚本令牌看不见的行与不存在同样回 404
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, uint(envID)).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}

	response.Success(c, gin.H{"data": env.ToDict()})
}

func (h *EnvHandler) Enable(c *gin.Context) {
	envID, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	var env model.EnvVar
	// #187：派生脚本令牌范围外的行当作不存在
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, envID).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}
	database.DB.Model(&env).Update("enabled", true)
	env.Enabled = true
	response.Success(c, gin.H{"message": "已启用", "data": env.ToDict()})
}

func (h *EnvHandler) Disable(c *gin.Context) {
	envID, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	var env model.EnvVar
	// #187：派生脚本令牌范围外的行当作不存在
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, envID).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}
	database.DB.Model(&env).Update("enabled", false)
	env.Enabled = false
	response.Success(c, gin.H{"message": "已禁用", "data": env.ToDict()})
}

func (h *EnvHandler) BatchDelete(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	result := database.DB.Where("id IN ?", req.IDs).Delete(&model.EnvVar{})
	response.Success(c, gin.H{
		"message": fmt.Sprintf("已删除 %d 个环境变量", result.RowsAffected),
	})
}

func (h *EnvHandler) BatchEnable(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	result := database.DB.Model(&model.EnvVar{}).Where("id IN ?", req.IDs).Update("enabled", true)
	response.Success(c, gin.H{
		"message": fmt.Sprintf("已启用 %d 个环境变量", result.RowsAffected),
	})
}

func (h *EnvHandler) BatchDisable(c *gin.Context) {
	var req struct {
		IDs []uint `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	result := database.DB.Model(&model.EnvVar{}).Where("id IN ?", req.IDs).Update("enabled", false)
	response.Success(c, gin.H{
		"message": fmt.Sprintf("已禁用 %d 个环境变量", result.RowsAffected),
	})
}

func (h *EnvHandler) BatchRename(c *gin.Context) {
	var req struct {
		IDs     []uint `json:"ids" binding:"required"`
		Name    string `json:"name"`
		Search  string `json:"search"`
		Replace string `json:"replace"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	directName := strings.TrimSpace(req.Name)
	if directName != "" {
		if !envNamePattern.MatchString(directName) {
			response.BadRequest(c, fmt.Sprintf("变量名 '%s' 格式无效", directName))
			return
		}
		if err := database.DB.Model(&model.EnvVar{}).Where("id IN ?", req.IDs).Update("name", directName).Error; err != nil {
			response.InternalError(c, "批量改名失败")
			return
		}
		response.Success(c, gin.H{"message": fmt.Sprintf("已将 %d 个变量重命名为 %s", len(req.IDs), directName)})
		return
	}

	search := strings.TrimSpace(req.Search)
	if search == "" {
		response.BadRequest(c, "查找内容不能为空")
		return
	}

	var envs []model.EnvVar
	if err := database.DB.Where("id IN ?", req.IDs).Find(&envs).Error; err != nil {
		response.InternalError(c, "批量改名失败")
		return
	}
	if len(envs) == 0 {
		response.NotFound(c, "未找到选中的环境变量")
		return
	}

	updates := make(map[uint]string, len(envs))
	for _, env := range envs {
		nextName := strings.ReplaceAll(env.Name, search, req.Replace)
		if nextName == env.Name {
			continue
		}
		if !envNamePattern.MatchString(nextName) {
			response.BadRequest(c, fmt.Sprintf("变量名 '%s' 修改后格式无效", nextName))
			return
		}
		updates[env.ID] = nextName
	}

	if len(updates) == 0 {
		response.BadRequest(c, "选中的变量名中未找到匹配内容")
		return
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		for envID, nextName := range updates {
			if err := tx.Model(&model.EnvVar{}).Where("id = ?", envID).Update("name", nextName).Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		response.InternalError(c, "批量改名失败")
		return
	}

	response.Success(c, gin.H{
		"message": fmt.Sprintf("已批量改名 %d 个环境变量", len(updates)),
	})
}

func (h *EnvHandler) Sort(c *gin.Context) {
	var req struct {
		SourceID uint  `json:"source_id" binding:"required"`
		TargetID *uint `json:"target_id"`
		// Position 是落点：插到 target 的前面还是后面，与 PUT /tasks/sort 同名同义（契约 C4）。
		// 只认 "after"，空串和拼错的值一律按 "before"；不带这个键（老脚本、v1.3.9 及以前的 APP）同样按 before。
		// target 为空时不看它：一律移到 source 所在桶的末尾（见 reorderEnvWithinSortBucket）。
		// 🔴 与 env 行上的数值字段 position（桶内排序值，PUT /envs/:id 可写）同名不同义，别混用。
		Position string `json:"position"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}
	insertAfter := strings.EqualFold(strings.TrimSpace(req.Position), "after")

	var source model.EnvVar
	if err := database.DB.First(&source, req.SourceID).Error; err != nil {
		response.NotFound(c, "源环境变量不存在")
		return
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		return reorderEnvWithinSortBucket(tx, req.SourceID, req.TargetID, insertAfter)
	}); err != nil {
		switch err.Error() {
		case "源环境变量不存在", "目标环境变量不存在":
			response.NotFound(c, err.Error())
		default:
			response.BadRequest(c, err.Error())
		}
		return
	}

	response.Success(c, gin.H{"message": "排序更新成功"})
}

func (h *EnvHandler) Groups(c *gin.Context) {
	var rawGroups []string
	database.DB.Raw(`SELECT "group" FROM env_vars WHERE "group" != ''`).Scan(&rawGroups)

	groupSet := make(map[string]struct{})
	for _, raw := range rawGroups {
		for _, group := range model.SplitEnvGroups(raw) {
			groupSet[group] = struct{}{}
		}
	}

	groups := make([]string, 0, len(groupSet))
	for group := range groupSet {
		groups = append(groups, group)
	}
	sort.Strings(groups)

	response.Success(c, gin.H{"data": groups})
}

// envNameCount 是 /envs/names 的一项：变量名 + 全库同名条数。
type envNameCount struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// Names 按变量名聚合，给前端「变量名筛选」下拉提供选项与条数，形态与 Groups 对齐。
//
// 🔴 count 的口径是【全库同名条数】，刻意不跟随当前的 keyword / groups / enabled 筛选：
// 它与 UpsertByName 冲突文案里那句「存在 N 条名为 'X' 的环境变量」是同一个 N，两处必须对得上。
// 若改成筛选后的条数，同一个变量名会在下拉里和报错里显示两个不同的数字。
func (h *EnvHandler) Names(c *gin.Context) {
	var rows []envNameCount
	database.DB.Raw(`SELECT name, COUNT(*) AS count FROM env_vars WHERE name != '' GROUP BY name ORDER BY name ASC`).Scan(&rows)

	// Scan 到空结果时 rows 仍是 nil，直接返回会序列化成 null；/envs/groups 空库返回的是 []，
	// 两个下拉接口的空值形态保持一致。
	data := make([]envNameCount, 0, len(rows))
	data = append(data, rows...)
	response.Success(c, gin.H{"data": data})
}

func parseEnvExportIDs(raw string) []uint {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == '\t' || r == ' '
	})

	seen := make(map[uint]struct{}, len(fields))
	result := make([]uint, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field == "" {
			continue
		}
		parsed, err := strconv.ParseUint(field, 10, 32)
		if err != nil || parsed == 0 {
			continue
		}
		id := uint(parsed)
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		result = append(result, id)
	}
	return result
}

func applyEnvExportIDs(query *gorm.DB, ids []uint) *gorm.DB {
	if len(ids) == 0 {
		return query
	}
	return query.Where("id IN ?", ids)
}

func (h *EnvHandler) Export(c *gin.Context) {
	var envs []model.EnvVar
	query := applyEnvExportIDs(applyScriptAccountScope(c, orderedEnvQuery()), parseEnvExportIDs(c.Query("ids")))
	query.Where("enabled = ?", true).Find(&envs)

	data := make(map[string]string)
	for _, e := range envs {
		data[e.Name] = e.Value
	}

	response.Success(c, gin.H{"data": data})
}

func (h *EnvHandler) ExportAll(c *gin.Context) {
	var envs []model.EnvVar
	applyEnvExportIDs(applyScriptAccountScope(c, orderedEnvQuery()), parseEnvExportIDs(c.Query("ids"))).Find(&envs)

	data := make([]map[string]interface{}, len(envs))
	for i, e := range envs {
		data[i] = map[string]interface{}{
			"name":    e.Name,
			"value":   e.Value,
			"remarks": e.Remarks,
			"group":   e.Group,
			"groups":  model.SplitEnvGroups(e.Group),
			"enabled": e.Enabled,
			// 「重要」标记永远带上（false 也带）；导入端只升不降，旧文件里的 false 不会取消标记（APP #16）。
			"important": e.Important,
		}
	}

	response.Success(c, gin.H{"data": data})
}

func (h *EnvHandler) ExportFiles(c *gin.Context) {
	var req struct {
		Format      string `json:"format"`
		EnabledOnly *bool  `json:"enabled_only"`
		IDs         []uint `json:"ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		req.Format = "all"
	}
	if req.Format == "" {
		req.Format = "all"
	}

	query := applyEnvExportIDs(applyScriptAccountScope(c, orderedEnvQuery()), req.IDs)
	if len(req.IDs) == 0 && req.EnabledOnly != nil && *req.EnabledOnly {
		query = query.Where("enabled = ?", true)
	}

	var envs []model.EnvVar
	query.Find(&envs)

	grouped := groupEnvs(envs)

	result := make(map[string]string)
	if req.Format == "shell" || req.Format == "all" {
		result["shell"] = exportShell(grouped)
	}
	if req.Format == "js" || req.Format == "all" {
		result["js"] = exportJS(grouped)
	}
	if req.Format == "python" || req.Format == "all" {
		result["python"] = exportPython(grouped)
	}

	response.Success(c, gin.H{"data": result})
}

func groupEnvs(envs []model.EnvVar) map[string]string {
	grouped := make(map[string][]string)
	for _, e := range envs {
		grouped[e.Name] = append(grouped[e.Name], e.Value)
	}
	result := make(map[string]string)
	for name, vals := range grouped {
		result[name] = service.JoinTaskEnvValues(vals)
	}
	return result
}

func exportShell(envs map[string]string) string {
	var b strings.Builder
	b.WriteString("#!/bin/bash\n")
	b.WriteString("# 呆呆面板 - 环境变量\n\n")

	keys := sortedKeys(envs)
	for _, k := range keys {
		v := envs[k]
		escaped := strings.ReplaceAll(v, "'", "'\\''")
		b.WriteString(fmt.Sprintf("export %s='%s'\n", k, escaped))
	}
	return b.String()
}

func exportJS(envs map[string]string) string {
	var b strings.Builder
	b.WriteString("// 呆呆面板 - 环境变量\n\n")

	keys := sortedKeys(envs)
	for _, k := range keys {
		v := envs[k]
		escaped := strings.ReplaceAll(v, "\\", "\\\\")
		escaped = strings.ReplaceAll(escaped, "\"", "\\\"")
		escaped = strings.ReplaceAll(escaped, "\n", "\\n")
		b.WriteString(fmt.Sprintf("process.env.%s = \"%s\";\n", k, escaped))
	}
	return b.String()
}

func exportPython(envs map[string]string) string {
	var b strings.Builder
	b.WriteString("# -*- coding: utf-8 -*-\n")
	b.WriteString("# 呆呆面板 - 环境变量\n")
	b.WriteString("import os\n\n")

	keys := sortedKeys(envs)
	for _, k := range keys {
		v := envs[k]
		escaped := strings.ReplaceAll(v, "'", "\\'")
		escaped = strings.ReplaceAll(escaped, "\n", "\\n")
		b.WriteString(fmt.Sprintf("os.environ['%s'] = '%s'\n", k, escaped))
	}
	return b.String()
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func (h *EnvHandler) Import(c *gin.Context) {
	var req struct {
		Envs []map[string]interface{} `json:"envs" binding:"required"`
		Mode string                   `json:"mode"`
	}
	limitEnvRequestBody(c)
	if err := c.ShouldBindJSON(&req); err != nil {
		if isRequestBodyTooLarge(err) {
			response.BadRequest(c, "请求体过大（最大 1MB）")
			return
		}
		response.BadRequest(c, "请求参数错误")
		return
	}

	if req.Mode == "" {
		req.Mode = "merge"
	}

	if req.Mode == "replace" {
		database.DB.Where("1 = 1").Delete(&model.EnvVar{})
	}

	imported := 0
	updated := 0
	errors := []string{}

	for i, item := range req.Envs {
		name, _ := item["name"].(string)
		value, _ := item["value"].(string)
		if name == "" {
			errors = append(errors, fmt.Sprintf("第 %d 项: 缺少名称", i+1))
			continue
		}

		if !envNamePattern.MatchString(name) {
			errors = append(errors, fmt.Sprintf("第 %d 项: 名称 '%s' 格式无效", i+1, name))
			continue
		}

		remarks, _ := item["remarks"].(string)
		group, hasGroup := envGroupValueFromImportItem(item)
		// 「重要」标记只认 JSON 布尔 true（APP #16），字符串 "true" 不算，与下面读 enabled 的口径一致。
		// merge 命中已有变量时只升不降，见下方。
		important, _ := item["important"].(bool)

		enabled := true
		if statusVal, ok := item["status"].(float64); ok {
			enabled = statusVal == 0
		} else if enabledVal, ok := item["enabled"].(bool); ok {
			enabled = enabledVal
		}

		if req.Mode == "merge" {
			// Match the same business identity as POST /envs: (name, remarks).
			// On hit we overwrite value / group / enabled so imports keep the
			// row stable across token refreshes instead of accumulating
			// duplicates when the value changes.
			var existing model.EnvVar
			if database.DB.Where("name = ? AND remarks = ?", name, remarks).First(&existing).Error == nil {
				updates := map[string]interface{}{
					"value":   value,
					"enabled": enabled,
				}
				if hasGroup {
					updates["group"] = group
				}
				// 只升不降：文件里是 true 才写 true；false / 没这个键一律不动。
				// 否则拿一份旧导出文件（老 APP 会把每条的 "important":false 原样带回）merge 一次，
				// 用户后来标的重要变量就被静默取消了。取消标记只能在界面上显式操作，或显式 PUT {"important":false}。
				// 🔴 别「顺手统一」成上面 hasGroup 那种「有键就写」的写法。
				if important {
					updates["important"] = true
				}
				database.DB.Model(&existing).Updates(updates)
				imported++
				updated++
				continue
			}
		}

		if req.Mode == "merge_value" {
			// #161：名称 + 值都相同才算同一条，命中时值本来就一样，只更新备注 / 分组 / 启用 / 重要。
			// 同一文件里重复的「名称 + 值」，第二条会命中第一条刚建的行，自然只落一条。
			var existing model.EnvVar
			if database.DB.Where("name = ? AND value = ?", name, value).First(&existing).Error == nil {
				updates := map[string]interface{}{
					"enabled": enabled,
				}
				// 备注有键才写，省略 remarks 的条目不会把已有备注清空
				if _, ok := item["remarks"]; ok {
					updates["remarks"] = remarks
				}
				if hasGroup {
					updates["group"] = group
				}
				// 重要只升不降，口径同 merge
				if important {
					updates["important"] = true
				}
				database.DB.Model(&existing).Updates(updates)
				imported++
				updated++
				continue
			}
		}

		nextPos, err := nextEnvPosition(database.DB, envNormalSortOrder)
		if err != nil {
			errors = append(errors, fmt.Sprintf("item %d: %s", i+1, err.Error()))
			continue
		}

		env := model.EnvVar{
			Name:      name,
			Value:     value,
			Remarks:   remarks,
			Group:     group,
			Enabled:   enabled,
			SortOrder: envNormalSortOrder,
			Position:  nextPos,
			// 新建的行（merge 没命中、replace 清空后）按文件原样写「重要」标记。
			Important: important,
		}
		if err := database.DB.Create(&env).Error; err != nil {
			errors = append(errors, fmt.Sprintf("item %d: %s", i+1, err.Error()))
			continue
		}
		if !enabled {
			// EnvVar.Enabled 带 `default:true`：GORM 插入时会把零值 false 换成默认值 true 写进 INSERT，
			// 文件里禁用的变量（enabled:false、青龙 status:1）导入后会被静默重新启用，「导出 → 替换导入」一圈禁用的全活了。
			// 照 UpsertByName、restoreEnvVars 的做法，建完再补写一次 false（merge 命中走的是 map 更新，不受影响）。
			// 补写失败时这一行已经建好（是启用的），照样算进导入数，同时在 errors 里点名，让调用方知道禁用状态没写进去。
			if err := database.DB.Model(&model.EnvVar{}).Where("id = ?", env.ID).Update("enabled", false).Error; err != nil {
				errors = append(errors, fmt.Sprintf("item %d: 已导入，但没能设为禁用: %s", i+1, err.Error()))
			}
		}
		imported++
	}

	if imported == 0 && len(errors) > 0 {
		response.BadRequest(c, "没有成功导入任何环境变量")
		return
	}

	message := fmt.Sprintf("成功导入 %d 个环境变量", imported)
	if updated > 0 {
		message += fmt.Sprintf("（新建 %d 个，更新 %d 个）", imported-updated, updated)
	}
	c.JSON(201, gin.H{
		"message": message,
		"errors":  errors,
		"created": imported - updated,
		"updated": updated,
	})
}

// MoveToTop 把变量移入置顶区，追加到置顶区【末尾】（#131：先置顶的排在前面）。
//
// 原来取「置顶区最小 position - 1000」，后置顶的反而挤到最上面。现在与取消置顶同一个套路
// （appendEnvToSortBucket：桶内最大 position + 1000）。
// 存量不迁移：已置顶项彼此的相对顺序原样保留 —— 拖拽会把整桶重编号，分不清哪些顺序是用户手调的，
// 反转会毁掉手工排好的顺序；升级后新置顶的一律排在它们后面。
// 🔴 这个顺序同时是运行时同名多账号用 & 拼接的顺序（脚本里的「第 N 个账号」），语义变化要写进发布说明。
func (h *EnvHandler) MoveToTop(c *gin.Context) {
	id, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	var env model.EnvVar
	// #187：派生脚本令牌范围外的行当作不存在
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, id).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}

	// 已经在置顶区就原样返回（幂等）：Web 菜单按状态互斥不会发出这种请求，但 Open API 可以直调，
	// 再追加一次会把它从置顶区中间挪到末尾，等于偷偷改了用户排好的顺序。
	if env.SortOrder == envPinnedSortOrder {
		response.Success(c, gin.H{"message": "已置顶"})
		return
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		return appendEnvToSortBucket(tx, &env, envPinnedSortOrder)
	}); err != nil {
		response.InternalError(c, "置顶失败")
		return
	}

	response.Success(c, gin.H{"message": "已置顶"})
}

func (h *EnvHandler) CancelMoveToTop(c *gin.Context) {
	id, _ := strconv.ParseUint(c.Param("id"), 10, 32)
	var env model.EnvVar
	// #187：派生脚本令牌范围外的行当作不存在
	if err := applyScriptAccountScope(c, database.DB.Model(&model.EnvVar{})).First(&env, id).Error; err != nil {
		response.NotFound(c, "环境变量不存在")
		return
	}

	if err := database.DB.Transaction(func(tx *gorm.DB) error {
		return appendEnvToSortBucket(tx, &env, envNormalSortOrder)
	}); err != nil {
		response.InternalError(c, "取消置顶失败")
		return
	}

	response.Success(c, gin.H{"message": "已取消置顶"})
}

func (h *EnvHandler) BatchSetGroup(c *gin.Context) {
	var req struct {
		IDs    []uint   `json:"ids" binding:"required"`
		Group  string   `json:"group"`
		Groups []string `json:"groups"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "请求参数错误")
		return
	}

	result := database.DB.Model(&model.EnvVar{}).
		Where("id IN ?", req.IDs).
		Updates(map[string]interface{}{"group": normalizeEnvGroupsPayload(req.Group, req.Groups)})
	if result.Error != nil {
		response.InternalError(c, "批量分组失败")
		return
	}

	response.Success(c, gin.H{"message": fmt.Sprintf("已更新 %d 个变量的分组", result.RowsAffected)})
}

func (h *EnvHandler) RegisterRoutes(r *gin.RouterGroup) {
	envs := r.Group("/envs", middleware.JWTAuth(), middleware.OpenAPIAccess("envs"), middleware.RequireRole("operator"))
	{
		envs.GET("", h.List)
		envs.GET("/:id", h.Get)
		envs.POST("", h.Create)
		// by-name 走独立静态路径：POST /envs 保持纯 insert（青龙兼容），
		// 需要按名字 upsert 的脚本走这里。
		envs.PUT("/by-name", h.UpsertByName)
		envs.PUT("/:id", h.Update)
		envs.DELETE("/:id", h.Delete)
		envs.PUT("/:id/enable", h.Enable)
		envs.PUT("/:id/disable", h.Disable)
		envs.DELETE("/batch", h.BatchDelete)
		envs.PUT("/batch/rename", h.BatchRename)
		envs.PUT("/batch/enable", h.BatchEnable)
		envs.PUT("/batch/disable", h.BatchDisable)
		envs.PUT("/batch/group", h.BatchSetGroup)
		envs.GET("/export", h.Export)
		envs.PUT("/sort", h.Sort)
		envs.PUT("/:id/move-top", h.MoveToTop)
		envs.PUT("/:id/cancel-top", h.CancelMoveToTop)
		envs.GET("/groups", h.Groups)
		// 与 /groups 同理：静态路径优先于上面的 /:id，不会被当成 id 走进 Get。
		envs.GET("/names", h.Names)
		envs.GET("/export-all", h.ExportAll)
		envs.POST("/export-files", h.ExportFiles)
		envs.POST("/import", h.Import)
	}
}
