package webapi

import (
	"context"
	"database/sql"
	"time"

	aop "github.com/chainreactors/cyber/aop"
	"github.com/uptrace/bun"
)

// scanUsage 是用量与任务列表唯一的事件入口。taskIDs=nil 为全局；否则仅扫描
// 给定会话和任务的子 Agent 与评估调用登记表。activity 只观察原有业务会话活动，不改变列表时间语义。
// visit 的 role 只在登记表自带角色时非空（评估调用 usageRoleEvaluator、压缩调用 usageRoleCompactor、审批判断 usageRoleJudge）；为空时按 sessions 映射取角色。
func (s *taskStore) scanUsage(ctx context.Context, sessions map[string]usageSessionRef, taskIDs []string,
	start, end time.Time, activity func(string, time.Time), visit func(session, role, task, owner string, at time.Time, usage *aop.TokenUsage)) (int, error) {
	skipped := 0
	count := func(session, role, task, owner, rawAt string, usage *aop.TokenUsage) {
		at, err := time.Parse(time.RFC3339Nano, rawAt)
		if err != nil {
			skipped++
			return
		}
		if (!start.IsZero() && at.Before(start)) || (!end.IsZero() && !at.Before(end)) {
			return
		}
		visit(session, role, task, owner, at, usage)
	}
	err := s.read(ctx, func(ctx context.Context, db bun.IDB) error {
		scanEvents := func(where string, args []any) error {
			if !start.IsZero() {
				where += ` AND substr(created_at, 1, 10) COLLATE "C" >= ?`
				args = append(args, start.UTC().Format("2006-01-02"))
			}
			if !end.IsZero() {
				where += ` AND substr(created_at, 1, 10) COLLATE "C" <= ?`
				args = append(args, end.UTC().Format("2006-01-02"))
			}
			return scanRows(db.QueryContext(ctx, `SELECT session_id, created_at, event_proto, COALESCE(owner_user_id, '') FROM chat_aop_events WHERE `+where, args...))(func(rows *sql.Rows) error {
				var session, rawAt, owner string
				var raw []byte
				if err := rows.Scan(&session, &rawAt, &raw, &owner); err != nil {
					return err
				}
				ref := sessions[session]
				if ref.role == "subagent" {
					return nil
				}
				if activity != nil {
					activity(ref.taskID, parseAt(rawAt))
				}
				usage, err := eventUsage(raw)
				if err != nil {
					skipped++
					return nil
				}
				if usage != nil {
					count(session, "", ref.taskID, owner, rawAt, usage)
				}
				return nil
			})
		}
		if taskIDs == nil {
			if err := scanEvents("TRUE", nil); err != nil {
				return err
			}
		} else {
			ids := make([]string, 0, len(sessions))
			for id := range sessions {
				ids = append(ids, id)
			}
			if err := inChunks(ids, func(p string, args []any) error { return scanEvents("session_id IN ("+p+")", args) }); err != nil {
				return err
			}
		}
		// 登记表：子 Agent（webapi_subsession_usage，角色按会话映射）、评估调用（webapi_eval_usage，角色 evaluator）
		// 、上下文压缩调用（webapi_compact_usage，角色 compactor，B-R4）与审批判断调用（webapi_judge_usage，角色 judge，AP2）。
		for _, table := range []struct{ name, role string }{{"webapi_subsession_usage", ""}, {"webapi_eval_usage", usageRoleEvaluator}, {"webapi_compact_usage", usageRoleCompactor}, {"webapi_judge_usage", usageRoleJudge}} {
			query := `SELECT session_id, task_id, model, input_tokens, output_tokens, total_tokens, cache_read_tokens, cache_write_tokens, created_at, COALESCE(owner_user_id, '') FROM ` + table.name
			var args []any
			if taskIDs != nil {
				query += ` WHERE task_id IN (?)`
				args = []any{bun.In(taskIDs)}
			}
			if err := scanRows(db.QueryContext(ctx, query, args...))(func(rows *sql.Rows) error {
				var session, task, model, at, owner string
				var input, output, total, cacheRead, cacheWrite uint64
				if err := rows.Scan(&session, &task, &model, &input, &output, &total, &cacheRead, &cacheWrite, &at, &owner); err != nil {
					return err
				}
				// 全局历史口径按会话映射归属；任务查询按登记表 task_id 取数。评估行的会话是研究会话（未归属时为空），
				// 两种口径一致；未归属的评估行在全局归 task_id=""。
				if taskIDs == nil {
					task = sessions[session].taskID
				}
				count(session, table.role, task, owner, at, &aop.TokenUsage{Model: model, InputTokens: input, OutputTokens: output, TotalTokens: total, Detail: map[string]uint64{"cache_read": cacheRead, "cache_write": cacheWrite}})
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return skipped, err
}
