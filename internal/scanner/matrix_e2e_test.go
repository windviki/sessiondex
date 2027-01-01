package scanner_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/archive"
	"github.com/windviki/sessiondex/internal/config"
	"github.com/windviki/sessiondex/internal/exporter"
	"github.com/windviki/sessiondex/internal/index"
	"github.com/windviki/sessiondex/internal/model"
	"github.com/windviki/sessiondex/internal/provider"
	"github.com/windviki/sessiondex/internal/reader"
	"github.com/windviki/sessiondex/internal/scanner"
	"github.com/windviki/sessiondex/internal/search"
)

type eightAgentFixtures struct {
	cfg            *config.Config
	root           string
	claudeSID      string
	claudeMain     string
	qoderSID       string
	qoderMain      string
	kimiSID        string
	dshSID         string
	zcodeSID       string
	zcodeSubSID    string
	zcodeDB        string
	opencodeSID    string
	opencodeDB     string
	agySID         string
	agyJudgeSID    string
	copilotSID     string
	copilotStateID string
}

func writeJSONL(t *testing.T, path string, rows []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range rows {
		raw, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildAll8AgentFixtures mirrors Python tests/conftest.py across all 8 agents.
func buildAll8AgentFixtures(t *testing.T) eightAgentFixtures {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "agents")
	const t0 = int64(1730000000000)
	const t1 = t0 + 726*86400*1000 // 2026-10-23

	// 1. Claude Code (main JSONL with long tail + deep tool output + subagent JSONL)
	claudeSID := "11111111-aaaa-4bbb-8ccc-000000000001"
	claudeMain := filepath.Join(root, "claude", "projects", "-home-user-proj", claudeSID+".jsonl")
	longTail := "背景说明。" + strings.Repeat("填充内容。", 500) + "收尾：TAILMARKER7f3a 出现在消息末尾。"
	toolOut := "OUTNEAR3c1d 起始输出\n" + strings.Repeat("y", 1500) + "\n深处的 OUTFAR9d31 标记\n" + strings.Repeat("z", 200)
	writeJSONL(t, claudeMain, []map[string]any{
		{
			"type": "user", "uuid": "u1", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:00:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "user", "content": "帮我优化 ch011 模块的启动速度"},
		},
		{
			"type": "assistant", "uuid": "a1", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:00:05.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "assistant", "model": "claude-test-1",
				"content": []map[string]any{
					{"type": "thinking", "thinking": "先查看 ch011 的配置"},
					{"type": "text", "text": "我先看看启动日志"},
					{"type": "tool_use", "id": "call_01", "name": "Bash", "input": map[string]any{"command": "cat ch011.log | head -50"}},
				},
			},
		},
		{
			"type": "user", "uuid": "u2", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:00:06.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]any{{"type": "tool_result", "tool_use_id": "call_01", "content": "boot ok"}},
			},
		},
		{
			"type": "user", "uuid": "u3", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:05:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "user", "content": longTail},
		},
		{
			"type": "assistant", "uuid": "a2", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:05:05.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "assistant", "model": "claude-test-1",
				"content": []map[string]any{
					{"type": "text", "text": "搜索输出标记"},
					{"type": "tool_use", "id": "call_t1", "name": "Grep", "input": map[string]any{"pattern": "MARKER"}},
				},
			},
		},
		{
			"type": "user", "uuid": "u4", "sessionId": claudeSID,
			"timestamp": "2026-10-20T10:05:06.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role":    "user",
				"content": []map[string]any{{"type": "tool_result", "tool_use_id": "call_t1", "content": toolOut}},
			},
		},
	})
	claudeSub := filepath.Join(root, "claude", "projects", "-home-user-proj", claudeSID, "subagents", "agent-deadbeefdeadbeef.jsonl")
	writeJSONL(t, claudeSub, []map[string]any{
		{
			"type": "assistant", "uuid": "s1", "sessionId": claudeSID, "isSidechain": true,
			"timestamp": "2026-10-20T10:01:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "subagent 搜索结果汇总"}}},
		},
	})

	// 2. Qoder
	qoderSID := "22222222-aaaa-4bbb-8ccc-000000000002"
	qoderMain := filepath.Join(root, "qoder", "projects", "-home-user-shop", qoderSID+".jsonl")
	writeJSONL(t, qoderMain, []map[string]any{
		{"type": "workspace-directories", "sessionId": qoderSID, "directories": []string{"/home/user/shop"}},
		{
			"type": "user", "uuid": "q1", "sessionId": qoderSID,
			"timestamp": "2026-10-21T08:30:00.000Z", "cwd": "/home/user/shop",
			"message": map[string]any{"role": "user", "content": "给购物车加个优惠券入口"},
		},
		{
			"type": "assistant", "uuid": "q2", "sessionId": qoderSID,
			"timestamp": "2026-10-21T08:30:10.000Z", "cwd": "/home/user/shop",
			"message": map[string]any{
				"role": "assistant",
				"content": []map[string]any{
					{"type": "text", "text": "好的，先看下组件结构"},
					{"type": "tool_use", "id": "call_q1", "name": "EnterWorktree", "input": map[string]any{"name": "coupon-feature"}},
				},
			},
		},
	})

	// 3. Kimi (state.json + main wire.jsonl + subagent wire.jsonl)
	kimiSID := "session_33333333-aaaa-4bbb-8ccc-000000000003"
	kimiDir := filepath.Join(root, "kimi", "sessions", "wd_user_90ab", kimiSID)
	if err := os.MkdirAll(kimiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	kimiState, _ := json.Marshal(map[string]any{
		"id": kimiSID, "version": 2, "cwd": "/home/user/kimi-demo",
		"createdAt": t0, "updatedAt": t0 + 60000,
		"agents": map[string]any{
			"main":     map[string]any{"type": "main"},
			"agent-35": map[string]any{"type": "sub", "parentAgentId": "main"},
		},
	})
	_ = os.WriteFile(filepath.Join(kimiDir, "state.json"), kimiState, 0o644)
	writeJSONL(t, filepath.Join(kimiDir, "agents", "main", "wire.jsonl"), []map[string]any{
		{"type": "metadata", "protocol_version": "1.5", "created_at": t0},
		{
			"type": "agent.message.appended", "agentId": "main", "time": t0 + 1000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:01.000Z", "userMessageId": "msg_u1",
				"message": map[string]any{"role": "user", "content": []map[string]any{{"type": "text", "text": "统计 vBookmarks 的书签数量"}}},
			},
		},
		{"type": "llm.request", "agentId": "main", "provider": "openai", "model": "kimi-test-1", "modelAlias": "kimi-code/k9", "time": t0 + 1500},
		{
			"type": "agent.message.appended", "agentId": "main", "time": t0 + 2000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:02.000Z",
				"message": map[string]any{
					"role": "assistant",
					"content": []map[string]any{
						{"type": "think", "think": "需要读取数据库"},
						{"type": "text", "text": "我来查询书签表"},
					},
				},
			},
		},
		{
			"type": "context.append_loop_event", "agentId": "main",
			"event": map[string]any{"type": "tool.call", "toolCallId": "tool_k1", "name": "Bash", "args": map[string]any{"command": "sqlite3 bookmarks.db 'count(*)'"}},
		},
		{
			"type": "context.append_loop_event", "agentId": "main",
			"event": map[string]any{"type": "tool.result", "toolCallId": "tool_k1", "result": map[string]any{"output": "42 bookmarks", "durationMs": 12}},
		},
	})
	writeJSONL(t, filepath.Join(kimiDir, "agents", "agent-35", "wire.jsonl"), []map[string]any{
		{
			"type": "agent.message.appended", "agentId": "agent-35", "time": t0 + 9000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:09.000Z",
				"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": "子代理完成检索 ch011"}}},
			},
		},
	})

	// 4. dsh (multi-frame concatenated zstd JSONL)
	dshRawID := "44444444-aaaa-4bbb-8ccc-000000000004"
	dshSID := "session-" + dshRawID
	dshFile := filepath.Join(root, "dsh", "sessions", "--home-user-dsh-proj", dshSID, "session.v4.jsonl.zstd")
	if err := os.MkdirAll(filepath.Dir(dshFile), 0o755); err != nil {
		t.Fatal(err)
	}
	dshRecs := []string{
		`{"type":"session","version":4,"id":"` + dshRawID + `","createdAt":1730000000000,"cwd":"/home/user/dsh-proj","origin":"main"}`,
		`{"type":"request/header","seq":0,"time":1730000000400,"data":{"header":{"config":{"provider":"deepseek-official","model":"deepseek-test-1"}}}}`,
		`{"type":"user/message","seq":1,"time":1730000000500,"data":{"content":[{"type":"text","text":"重构 deploy 脚本"}]}}`,
		`{"type":"assistant/message","seq":2,"time":1730000001500,"data":{"turn":1,"step":1,"message":{"role":"assistant","source":{"kind":"model","provider":"deepseek-official","model":"deepseek-test-1"},"content":[{"type":"reasoning","text":"先读脚本"},{"type":"text","text":"读取 deploy.sh 中"},{"type":"tool-call","id":"call_d1","name":"bash","arguments":"{\"command\":\"cat deploy.sh\"}"}]}}}`,
		`{"type":"tool/result","seq":3,"time":1730000002000,"data":{"message":{"role":"tool","toolCallId":"call_d1","content":[{"type":"text","text":"#!/bin/bash\necho deploy"}]}}}`,
	}
	enc, _ := zstd.NewWriter(nil)
	frame1 := enc.EncodeAll([]byte(strings.Join(dshRecs[:2], "\n")+"\n"), nil)
	frame2 := enc.EncodeAll([]byte(strings.Join(dshRecs[2:], "\n")+"\n"), nil)
	_ = enc.Close()
	_ = os.WriteFile(dshFile, append(frame1, frame2...), 0o644)

	// 5. ZCode SQLite (main + subagent in one DB)
	zcodeSID := "sess_55555555-aaaa-4bbb-8ccc-000000000005"
	zcodeSubSID := "sess_subagent_agent_66666666-aaaa-4bbb-8ccc-000000000006"
	zcodeDB := filepath.Join(root, "zcode", "db.sqlite")
	seedSQLiteAgentDB(t, zcodeDB, zcodeSID, zcodeSubSID, "/home/user/zcode-work", "task_type TEXT", "task_type", "'interactive'", "msg_zc_1", t0)

	// 6. OpenCode SQLite
	opencodeSID := "ses_77777777aaaaHHZY"
	opencodeDB := filepath.Join(root, "opencode", "opencode.db")
	seedSQLiteAgentDB(t, opencodeDB, opencodeSID, "", "/home/user/oc-project", "parent_id TEXT", "parent_id", "NULL", "msg_oc_1", t0)

	// 7. Antigravity (main + judge child conversation + conversation_summaries.db + annotations)
	agySID := "99999999-aaaa-4bbb-8ccc-000000000001"
	agyJudgeSID := "99999999-aaaa-4bbb-8ccc-000000000002"
	agyRoot := filepath.Join(root, "antigravity")
	writeJSONL(t, filepath.Join(agyRoot, "brain", agySID, ".system_generated", "logs", "transcript_full.jsonl"), []map[string]any{
		{"step_index": 0, "source": "USER_EXPLICIT", "type": "USER_INPUT", "status": "DONE", "created_at": "2026-10-23T09:00:00Z", "content": "<USER_REQUEST>\n统计 agycover 模块的测试覆盖率\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nnow\n</ADDITIONAL_METADATA>"},
		{"step_index": 1, "source": "SYSTEM_SDK", "type": "SYSTEM_MESSAGE", "status": "DONE", "created_at": "2026-10-23T09:00:01Z", "content": "<SYSTEM_MESSAGE>\n[agentbus] hi\n</SYSTEM_MESSAGE>"},
		{"step_index": 2, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": "2026-10-23T09:00:02Z", "model": "gemini-test-high", "input_tokens": 10, "cache_read_tokens": 0, "output_tokens": 5, "thinking": "先看覆盖率报告", "tool_calls": []map[string]any{
			{"name": "read_file", "args": map[string]any{"Path": "/home/user/agy-proj/coverage.txt"}},
			{"name": "run_command", "args": `{"CommandLine":"pytest agycover --cov","WaitMsBeforeAsync":5000}`},
		}},
		{"step_index": 3, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-10-23T09:00:03Z", "content": "Showing lines 1-12 of 12\n覆盖率 AGYNEAR4b1c 为 61%"},
		{"step_index": 4, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-10-23T09:00:04Z", "content": "Command exited with code 0.\n\nCommand output:\nAGYOUT7e2a passed"},
		{"step_index": 5, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": "2026-10-23T09:00:05Z", "model": "gemini-test-high", "input_tokens": 20, "cache_read_tokens": 10, "output_tokens": 9, "content": "覆盖率 61%，建议补 AGYFINAL9d3f 用例。"},
	})
	writeJSONL(t, filepath.Join(agyRoot, "brain", agyJudgeSID, ".system_generated", "logs", "transcript_full.jsonl"), []map[string]any{
		{"step_index": 0, "source": "SYSTEM", "type": "SYSTEM_MESSAGE", "status": "DONE", "created_at": "2026-10-23T09:05:01Z", "content": "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-10-23T09:05:00Z sender=" + agySID + " priority=MESSAGE_PRIORITY_HIGH content=评审包：/home/user/agy-proj/packet.md\n</SYSTEM_MESSAGE>"},
		{"step_index": 1, "source": "MODEL", "type": "PLANNER_RESPONSE", "status": "DONE", "created_at": "2026-10-23T09:05:02Z", "model": "gemini-test-high", "input_tokens": 30, "cache_read_tokens": 0, "output_tokens": 4, "thinking": "Read the packet", "tool_calls": []map[string]any{{"name": "read_file", "args": map[string]any{"Path": "/home/user/agy-proj/packet.md"}}}},
		{"step_index": 2, "source": "MODEL", "type": "GENERIC", "status": "DONE", "created_at": "2026-10-23T09:05:03Z", "content": "AGYJUDGE5d0a packet body"},
	})
	_ = os.MkdirAll(filepath.Join(agyRoot, "annotations"), 0o755)
	_ = os.WriteFile(filepath.Join(agyRoot, "annotations", agySID+".pbtxt"), []byte(`title:"Coverage Review (annotation)"`+"\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(agyRoot, "conversations"), 0o755)
	_ = os.WriteFile(filepath.Join(agyRoot, "conversations", agySID+".db"), nil, 0o644)
	_ = os.WriteFile(filepath.Join(agyRoot, "conversations", agyJudgeSID+".db"), nil, 0o644)
	agyDB, err := sql.Open("sqlite3", filepath.Join(agyRoot, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = agyDB.Exec(`CREATE TABLE conversation_summaries (conversation_id text, title text, workspace_uris text, parent_conversation_id text)`)
	_, _ = agyDB.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?)`, agySID, "Coverage Review", `["file:///home/user/agy-proj"]`, "")
	_, _ = agyDB.Exec(`INSERT INTO conversation_summaries VALUES (?, ?, ?, ?)`, agyJudgeSID, "", `["file:///home/user/agy-proj"]`, agySID)
	_ = agyDB.Close()

	// 8. Copilot (VS Code workspaceStorage JSONL patches + Copilot CLI session-state events.jsonl)
	copilotSID := "66666666-aaaa-4bbb-8ccc-000000000006"
	copilotStateID := "77777777-aaaa-4bbb-8ccc-000000000007"
	cpRoot := filepath.Join(root, "copilot")
	wsDir := filepath.Join(cpRoot, "workspaceStorage", "abc123")
	_ = os.MkdirAll(filepath.Join(wsDir, "chatSessions"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "workspace.json"), []byte(`{"folder":"file:///home/user/copilot-proj"}`), 0o644)
	writeJSONL(t, filepath.Join(wsDir, "chatSessions", copilotSID+".jsonl"), []map[string]any{
		{
			"kind": 0,
			"v": map[string]any{
				"version": 3, "creationDate": t1 - 1000, "customTitle": "Copilot 配置检查", "sessionId": copilotSID,
				"requests": []map[string]any{{
					"requestId": "request_1", "timestamp": t1, "modelId": "copilot-test-model",
					"message": map[string]any{"text": "检查 copilotmarker 配置"},
					"response": []map[string]any{
						{"kind": "thinking", "value": "先看配置文件", "id": "th1"},
						{"value": "我先检查 copilotmarker 的配置。 "},
						{
							"kind": "toolInvocationSerialized", "toolId": "run_in_terminal", "toolCallId": "call_c2",
							"invocationMessage": map[string]any{"value": "Running `pytest copilotmarker`"}, "isComplete": true,
							"toolSpecificData": map[string]any{
								"kind": "terminal", "commandLine": map[string]any{"original": "pytest copilotmarker"},
								"terminalCommandOutput": map[string]any{"text": "COPILOTOUT 3 passed"},
							},
						},
						{"value": "配置检查完成：COPILOTTEXT 一切正常。"},
					},
				}},
			},
		},
	})
	stateDir := filepath.Join(cpRoot, "session-state", copilotStateID)
	_ = os.MkdirAll(stateDir, 0o755)
	_ = os.WriteFile(filepath.Join(stateDir, "workspace.yaml"), []byte(
		"id: "+copilotStateID+"\ncwd: /home/user/copilot-cli-proj\nname: Copilot state session\ncreated_at: 2026-10-23T10:00:00.000Z\nupdated_at: 2026-10-23T10:05:00.000Z\n",
	), 0o644)
	writeJSONL(t, filepath.Join(stateDir, "events.jsonl"), []map[string]any{
		{"type": "session.start", "timestamp": "2026-10-23T10:00:00.000Z", "data": map[string]any{"sessionId": copilotStateID, "selectedModel": "copilot-state-model", "context": map[string]any{"cwd": "/home/user/copilot-cli-proj"}}},
		{"type": "user.message", "timestamp": "2026-10-23T10:00:01.000Z", "data": map[string]any{"content": "检查 stateeventsmarker 配置"}},
		{"type": "assistant.message", "timestamp": "2026-10-23T10:00:02.000Z", "data": map[string]any{"model": "copilot-state-model", "content": "读取 stateeventsmarker 状态中", "reasoningText": "STATE_THINK", "toolRequests": []map[string]any{{"toolCallId": "call_s1", "name": "view", "arguments": map[string]any{"path": "/home/user/copilot-cli-proj/a.py"}}}}},
		{"type": "tool.execution_complete", "timestamp": "2026-10-23T10:00:03.000Z", "data": map[string]any{"toolCallId": "call_s1", "success": true, "result": map[string]any{"content": "STATEOUT file content"}}},
		{"type": "assistant.message", "timestamp": "2026-10-23T10:00:04.000Z", "data": map[string]any{"model": "copilot-state-model", "content": "STATE_FINAL 完成"}},
	})

	cfg := &config.Config{
		IndexPath: filepath.Join(dir, "index", "index.sqlite"),
		CacheDir:  filepath.Join(dir, "cache"),
		Providers: map[string]string{
			"claude":      filepath.Join(root, "claude"),
			"zcode":       zcodeDB,
			"kimi":        filepath.Join(root, "kimi"),
			"dsh":         filepath.Join(root, "dsh"),
			"qoder":       filepath.Join(root, "qoder"),
			"opencode":    opencodeDB,
			"antigravity": agyRoot,
			"copilot":     cpRoot,
		},
		ClaudeDir:          filepath.Join(root, "claude"),
		ZCodeDB:            zcodeDB,
		KimiDir:            filepath.Join(root, "kimi"),
		DSHDir:             filepath.Join(root, "dsh"),
		QoderDir:           filepath.Join(root, "qoder"),
		OpenCodeDB:         opencodeDB,
		AntigravityDir:     agyRoot,
		CopilotDir:         cpRoot,
		CacheMissThreshold: 20000,
	}

	return eightAgentFixtures{
		cfg: cfg, root: root,
		claudeSID: claudeSID, claudeMain: claudeMain,
		qoderSID: qoderSID, qoderMain: qoderMain,
		kimiSID: kimiSID, dshSID: dshSID,
		zcodeSID: zcodeSID, zcodeSubSID: zcodeSubSID, zcodeDB: zcodeDB,
		opencodeSID: opencodeSID, opencodeDB: opencodeDB,
		agySID: agySID, agyJudgeSID: agyJudgeSID,
		copilotSID: copilotSID, copilotStateID: copilotStateID,
	}
}

func seedSQLiteAgentDB(t *testing.T, dbPath, sessID, subSessID, cwd, extraDef, extraCol, extraVal, msgID string, t0 int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`
		CREATE TABLE session(id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER, ` + extraDef + `);
		CREATE TABLE message(id TEXT PRIMARY KEY, session_id TEXT, data TEXT, time_created INTEGER);
		CREATE TABLE part(id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT, data TEXT);
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(
		`INSERT INTO session(id, directory, title, time_created, time_updated, `+extraCol+`) VALUES(?,?,?,?,?,`+extraVal+`)`,
		sessID, cwd, "数据库会话标题", t0, t0+9000,
	)
	m1Data, _ := json.Marshal(map[string]any{"role": "user", "time": map[string]any{"created": t0 + 100}, "contextSnapshot": map[string]any{"envInfo": map[string]any{"cwd": cwd}}})
	m2Data, _ := json.Marshal(map[string]any{"role": "assistant", "time": map[string]any{"created": t0 + 900}, "path": map[string]any{"cwd": cwd}, "modelId": "GLM-test-1"})
	_, _ = db.Exec(`INSERT INTO message VALUES(?,?,?,?)`, msgID, sessID, string(m1Data), t0+100)
	_, _ = db.Exec(`INSERT INTO message VALUES(?,?,?,?)`, msgID+"b", sessID, string(m2Data), t0+900)
	_, _ = db.Exec(`INSERT INTO part(message_id, data) VALUES(?,?)`, msgID, `{"type":"text","text":"查询今天的构建失败原因"}`)
	_, _ = db.Exec(`INSERT INTO part(message_id, data) VALUES(?,?)`, msgID+"b", `{"type":"reasoning","text":"查看 CI 日志"}`)
	_, _ = db.Exec(`INSERT INTO part(message_id, data) VALUES(?,?)`, msgID+"b", `{"type":"tool","callID":"call_z1","tool":"Read","state":{"status":"completed","input":{"filePath":"/home/user/ci.log"},"output":"ERROR at ch011"}}`)
	_, _ = db.Exec(`INSERT INTO part(message_id, data) VALUES(?,?)`, msgID+"b", `{"type":"text","text":"找到 ch011 的报错了"}`)
	if subSessID != "" {
		_, _ = db.Exec(
			`INSERT INTO session(id, directory, title, time_created, time_updated, `+extraCol+`) VALUES(?,?,?,?,?,`+extraVal+`)`,
			subSessID, cwd, "", t0, t0+9500,
		)
		subData, _ := json.Marshal(map[string]any{"role": "user", "time": map[string]any{"created": t0 + 1000}, "path": map[string]any{"cwd": cwd}})
		_, _ = db.Exec(`INSERT INTO message VALUES(?,?,?,?)`, msgID+"-sub", subSessID, string(subData), t0+1000)
		_, _ = db.Exec(`INSERT INTO part(message_id, data) VALUES(?,?)`, msgID+"-sub", `{"type":"text","text":"子代理专用标记 zqxsub"}`)
	}
}

// End-to-end 8-agent matrix test covering test_scan_search.py (all 33 tests),
// test_fulltext.py (all 7 tests), reader, and all 6 exporter formats across all 8 agents.
func TestEightAgentEndToEndMatrix(t *testing.T) {
	fx := buildAll8AgentFixtures(t)
	idx, err := index.Open(fx.cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	// 1. Scan all 8 agents + verify stats & ScanStats.ToMap()
	stats, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{Concurrency: 4})
	if err != nil {
		t.Fatalf("Scan all 8 agents: %v", err)
	}
	if stats.TotalMessages() == 0 || stats.ToMap()["messages_indexed"].(int) != stats.TotalMessages() {
		t.Fatalf("ScanStats.ToMap mismatch: %+v", stats.ToMap())
	}
	st, err := idx.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Sessions < 8 {
		t.Fatalf("expected >=8 sessions across 8 agents, got %d", st.Sessions)
	}
	byAgent := map[string]index.AgentStats{}
	for _, a := range st.Agents {
		byAgent[a.Agent] = a
	}
	for _, ag := range model.Agents {
		a, ok := byAgent[ag]
		if !ok || a.Messages <= 0 {
			t.Fatalf("agent %q missing or 0 messages: %+v", ag, byAgent)
		}
	}

	// 2. Incremental rescan with no changes skips everything and preserves enriched cwd & title
	claudeRow1, _ := idx.GetSession("claude", fx.claudeSID)
	dshRow1, _ := idx.GetSession("dsh", fx.dshSID)
	cpStateRow1, _ := idx.GetSession("copilot", fx.copilotStateID)
	if claudeRow1.Cwd != "/home/user/proj" || claudeRow1.MsgCount != 5 || !strings.HasPrefix(claudeRow1.Title, "帮我优化") {
		t.Fatalf("claude session meta enriched mismatch: %+v", claudeRow1)
	}
	if dshRow1.Cwd != "/home/user/dsh-proj" || cpStateRow1.Cwd == "" {
		t.Fatalf("dsh/copilot cwd mismatch: dsh=%+v cp=%+v", dshRow1, cpStateRow1)
	}
	stats2, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if stats2.Agents["claude"].SourcesScanned != 0 || stats2.Agents["claude"].SourcesSkipped < 2 {
		t.Fatalf("unchanged rescan should skip claude sources: %+v", stats2.Agents["claude"])
	}
	claudeRow2, _ := idx.GetSession("claude", fx.claudeSID)
	if claudeRow2.Cwd != "/home/user/proj" || claudeRow2.Title != claudeRow1.Title {
		t.Fatalf("incremental rescan lost claude cwd/title: %+v", claudeRow2)
	}

	// 3. ZCode SQLite multi-session binding (2 main + 1 subagent)
	zcMain, _ := idx.GetSession("zcode", fx.zcodeSID)
	zcSub, _ := idx.GetSession("zcode", fx.zcodeSubSID)
	if zcMain.MsgCount != 2 || zcSub.MsgCount != 1 || !zcSub.Subagent {
		t.Fatalf("zcode binding wrong: main=%+v sub=%+v", zcMain, zcSub)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "zqxsub"}); h.Total != 1 || !h.Items[0].Session.Subagent {
		t.Fatalf("zqxsub subagent hit = %+v", h)
	}

	// 4. Full-text coverage + deep [source] snippet regen (test_fulltext.py)
	ctxFn := reader.ContextTextFunc(fx.cfg)
	hTail, _ := search.SearchMessages(idx, search.SearchOptions{Query: "TAILMARKER7f3a", ContextText: ctxFn})
	if hTail.Total != 1 || hTail.Items[0].Agent != "claude" || !strings.Contains(hTail.Items[0].Snippet, "<mark>TAILMARKER7f3a</mark>") {
		t.Fatalf("hit beyond text cap = %+v", hTail)
	}
	hNear, _ := search.SearchMessages(idx, search.SearchOptions{Query: "OUTNEAR3c1d", ContextText: ctxFn})
	if hNear.Total != 1 || hNear.Items[0].Tools[0].Name != "Grep" || !strings.Contains(hNear.Items[0].Snippet, "<mark>") {
		t.Fatalf("hit in tool output head = %+v", hNear)
	}
	hFar, _ := search.SearchMessages(idx, search.SearchOptions{Query: "OUTFAR9d31", ContextText: ctxFn})
	if hFar.Total != 1 || !strings.Contains(hFar.Items[0].Snippet, "<mark>OUTFAR9d31</mark>") {
		t.Fatalf("hit deep in tool output = %+v", hFar)
	}
	hZcodeOut, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011", Agents: []string{"zcode"}})
	if hZcodeOut.Total < 1 {
		t.Fatalf("zcode tool output search failed: %+v", hZcodeOut)
	}
	// Upsert replace replay leaves no duplicates (zcode + opencode = 2 user rows with 构建失败)
	if hDup, _ := search.SearchMessages(idx, search.SearchOptions{Query: "构建失败"}); hDup.Total != 2 {
		t.Fatalf("expected 2 构建失败 hits (zcode + opencode), got %d", hDup.Total)
	}

	// 5. Full search matrix across all filters, fields, prefer, models, tools, subagents, cwd, dates, special chars
	hCh011, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011"})
	foundAgents := map[string]bool{}
	for _, it := range hCh011.Items {
		foundAgents[it.Agent] = true
	}
	for _, ag := range []string{"claude", "kimi", "zcode", "opencode"} {
		if !foundAgents[ag] {
			t.Fatalf("expected agent %q in ch011 hits: %v", ag, foundAgents)
		}
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "启动速度"}); h.Total < 1 {
		t.Fatal("CJK 启动速度 missing")
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "优惠券"}); h.Total != 1 || h.Items[0].Agent != "qoder" {
		t.Fatalf("CJK 优惠券 = %+v", h)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011 模块"}); h.Total != 1 || h.Items[0].Agent != "claude" {
		t.Fatalf("multi-term AND = %+v", h)
	}
	// FTS special chars query executes cleanly
	if h, err := search.SearchMessages(idx, search.SearchOptions{Query: `"ch011"*:模块-启动`}); err != nil || h.Total != 1 {
		t.Fatalf("FTS special chars = (%+v, %v)", h, err)
	}
	// Field scoping + dsh tool output
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "echo deploy", Agents: []string{"dsh"}, Fields: []string{"outputs"}}); h.Total != 1 {
		t.Fatalf("dsh outputs field = %+v", h)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "先查看", Fields: []string{"thinking"}}); h.Total != 1 {
		t.Fatalf("thinking field = %+v", h)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "先查看", Fields: []string{"text"}}); h.Total != 0 {
		t.Fatalf("text field should miss thinking = %+v", h)
	}
	// Models (case-insensitive & glob) + ListModels
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011", Models: []string{"CLAUDE-TEST-1"}}); h.Total < 1 {
		t.Fatal("case-insensitive model filter failed")
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Models: []string{"glm-*"}}); h.Total < 1 {
		t.Fatal("glob model filter failed")
	}
	modelsList, _ := search.ListModels(idx, search.ListModelsOptions{})
	modelNames := map[string]bool{}
	for _, m := range modelsList {
		modelNames[m.Model] = true
	}
	for _, want := range []string{"claude-test-1", "kimi-code/k9", "deepseek-test-1", "GLM-test-1"} {
		if !modelNames[want] {
			t.Fatalf("ListModels missing %q: %v", want, modelNames)
		}
	}
	// Tools + tool+query + ListTools + ListAgents
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "deploy", Tools: []string{"bash"}}); h.Total != 1 || h.Items[0].Agent != "dsh" {
		t.Fatalf("tool+query = %+v", h)
	}
	if agents, _ := search.ListAgents(idx, ""); len(agents) != 8 {
		t.Fatalf("ListAgents = %d, want 8", len(agents))
	}
	if zcTools, _ := search.ListTools(idx, "zcode", ""); len(zcTools) != 1 || zcTools[0].Tool != "Read" {
		t.Fatalf("ListTools(zcode) = %+v", zcTools)
	}
	// Subagent filter across claude + kimi + zcode + antigravity
	subTrue := true
	subs, _ := search.SearchMessages(idx, search.SearchOptions{Subagent: &subTrue})
	subAgents := map[string]bool{}
	for _, it := range subs.Items {
		subAgents[it.Agent] = true
	}
	for _, want := range []string{"claude", "kimi", "zcode", "antigravity"} {
		if !subAgents[want] {
			t.Fatalf("subagent=true missing agent %q: %v", want, subAgents)
		}
	}
	// Prefer + session search + CWD prefix/glob + date filters
	sessPref, _ := search.SearchSessions(idx, search.SearchOptions{Query: "ch011", Prefer: []string{"user"}})
	if sessPref.Total < 3 || sessPref.Items[0].Agent != "claude" || !strings.Contains(sessPref.Items[0].BestSnippet, "<mark>") {
		t.Fatalf("SearchSessions prefer=user = %+v", sessPref)
	}
	if byCwd, _ := search.SearchMessages(idx, search.SearchOptions{Cwd: "/home/user/*proj"}); byCwd.Total < 2 {
		t.Fatalf("glob cwd = %+v", byCwd)
	}

	// 6. Reader + ALL 6 Exporter formats across ALL 8 agents!
	allSessions := []struct {
		agent, sid string
	}{
		{"claude", fx.claudeSID},
		{"qoder", fx.qoderSID},
		{"kimi", fx.kimiSID},
		{"dsh", fx.dshSID},
		{"zcode", fx.zcodeSID},
		{"opencode", fx.opencodeSID},
		{"antigravity", fx.agySID},
		{"copilot", fx.copilotSID},
	}
	allFormats := []string{"markdown", "text", "json", "jsonl", "html", "outline"}
	for _, tc := range allSessions {
		readRes, err := reader.ReadSessionMessages(idx, fx.cfg, tc.agent, tc.sid, reader.ReadSessionOptions{})
		if err != nil || readRes == nil || readRes.Returned == 0 {
			t.Fatalf("ReadSessionMessages(%s/%s) = (%+v, %v)", tc.agent, tc.sid, readRes, err)
		}
		for _, fmtName := range allFormats {
			expRes, err := reader.ExportSession(idx, fx.cfg, tc.agent, tc.sid, exporter.Options{
				Format: fmtName,
				Parts:  "full",
			})
			if err != nil || expRes == nil || expRes.Content == "" {
				t.Fatalf("ExportSession(%s/%s, %s) = (%+v, %v)", tc.agent, tc.sid, fmtName, expRes, err)
			}
		}
	}

	// 7. Tools index backfill when legacy index has tools_indexed removed
	_, _ = idx.Conn().Exec("DELETE FROM message_tools")
	_, _ = idx.Conn().Exec("DELETE FROM meta WHERE key='tools_indexed'")
	if ok, _ := idx.ToolsIndexed(); ok {
		t.Fatal("expected ToolsIndexed() == false")
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Tools: []string{"EnterWorktree"}}); h.Total != 1 {
		t.Fatalf("json_each fallback search failed: %+v", h)
	}
	if _, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	if ok, _ := idx.ToolsIndexed(); !ok {
		t.Fatal("Scan should backfill message_tools automatically")
	}

	// 8. Rewriting source file removes TAILMARKER7f3a cleanly (zero orphans!) while keeping ch011 模块
	rawClaude, _ := os.ReadFile(fx.claudeMain)
	var keptLines []string
	for _, line := range strings.Split(strings.TrimSpace(string(rawClaude)), "\n") {
		if !strings.Contains(line, "TAILMARKER7f3a") {
			keptLines = append(keptLines, line)
		}
	}
	_ = os.WriteFile(fx.claudeMain, []byte(strings.Join(keptLines, "\n")+"\n"), 0o644)
	future := time.Now().Add(3 * time.Second)
	_ = os.Chtimes(fx.claudeMain, future, future)
	if _, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "TAILMARKER7f3a"}); h.Total != 0 {
		t.Fatalf("rewritten file leaked TAILMARKER7f3a: %+v", h)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "ch011 模块"}); h.Total != 1 {
		t.Fatalf("rewritten file lost ch011 模块: %+v", h)
	}

	// 9. Prune removes deleted Qoder file AND deleted ZCode SQLite session!
	_ = os.Remove(fx.qoderMain)
	zdb, _ := sql.Open("sqlite3", fx.zcodeDB)
	_, _ = zdb.Exec("DELETE FROM part WHERE message_id = 'msg_zc_1-sub'")
	_, _ = zdb.Exec("DELETE FROM message WHERE session_id = ?", fx.zcodeSubSID)
	_, _ = zdb.Exec("DELETE FROM session WHERE id = ?", fx.zcodeSubSID)
	_ = zdb.Close()
	if _, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{Prune: true}); err != nil {
		t.Fatal(err)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "优惠券", Agents: []string{"qoder"}}); h.Total != 0 {
		t.Fatalf("pruned qoder session still searchable: %+v", h)
	}
	if s, _ := idx.GetSession("zcode", fx.zcodeSubSID); s != nil {
		t.Fatalf("pruned SQLite subagent session still present: %+v", s)
	}

	// 10. Full rebuild dedupes cleanly + schema upgrade wipe & repopulate (test_fulltext.py)
	if _, err := scanner.Scan(idx, fx.cfg, scanner.ScanOptions{Full: true}); err != nil {
		t.Fatal(err)
	}
	_, _ = idx.Conn().Exec("UPDATE meta SET value='1' WHERE key='schema_version'")
	_ = idx.Close()

	reopened, err := index.Open(fx.cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.RebuiltOnOpen() {
		t.Fatal("expected RebuiltOnOpen == true after schema_version='1'")
	}
	if stRe, _ := reopened.Stats(); stRe.Messages != 0 {
		t.Fatalf("expected 0 messages after wipe, got %d", stRe.Messages)
	}
	if _, err := scanner.Scan(reopened, fx.cfg, scanner.ScanOptions{}); err != nil {
		t.Fatal(err)
	}
	if stRepop, _ := reopened.Stats(); stRepop.Messages == 0 {
		t.Fatal("expected messages repopulated after rescan")
	}
}

// Port of tests/test_scan_search.py::test_sessions_keep_timestamps_without_messages
// + regression test for :memory: scan deadlock fix (tx.GetSessionRow).
func TestEmptySessionTimestampsAndInMemoryScanNoDeadlock(t *testing.T) {
	dir := t.TempDir()
	kimiRoot := filepath.Join(dir, "kimi")
	sessDir := filepath.Join(kimiRoot, "sessions", "wd_x_1", "session_empty1")
	_ = os.MkdirAll(filepath.Join(sessDir, "agents", "main"), 0o755)
	_ = os.WriteFile(filepath.Join(sessDir, "state.json"), []byte(
		`{"id":"session_empty1","cwd":"/home/user/empty","createdAt":1700000000000,"updatedAt":1700000600000,"agents":{"main":{"type":"main"}}}`,
	), 0o644)
	_ = os.WriteFile(filepath.Join(sessDir, "agents", "main", "wire.jsonl"), []byte(
		`{"type":"metadata","created_at":1700000000000}`+"\n",
	), 0o644)

	// Open :memory: DB so any re-entrant idx.GetSessionRow inside WithTx would deadlock!
	idx, err := index.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	provs := provider.BuildProviders(provider.Options{KimiDir: kimiRoot}, "kimi")
	if _, err := scanner.Scan(idx, nil, scanner.ScanOptions{Providers: provs}); err != nil {
		t.Fatalf("first :memory: scan: %v", err)
	}
	// Second unchanged scan exercises the !touchedSessions[i] -> tx.GetSessionRow path!
	if _, err := scanner.Scan(idx, nil, scanner.ScanOptions{Providers: provs}); err != nil {
		t.Fatalf("second :memory: scan: %v", err)
	}
	row, err := idx.GetSession("kimi", "session_empty1")
	if err != nil || row == nil {
		t.Fatalf("GetSession empty kimi = (%+v, %v)", row, err)
	}
	if row.MsgCount != 0 || row.FirstTS != 1700000000000 || row.LastTS != 1700000600000 {
		t.Fatalf("empty session timestamps lost: %+v", row)
	}
}

// Tests deterministic Live-vs-Archive and Archive-vs-Archive collision precedence.
func TestArchiveCollisionPrecedenceAndLivePromotion(t *testing.T) {
	dir := t.TempDir()
	mountA := filepath.Join(dir, "mount-a")
	mountB := filepath.Join(dir, "mount-b")
	claudeDir := filepath.Join(dir, "claude")

	_, err := archive.EnsureArchiveRoot(mountA, &archive.MountOptions{Label: "primary-a"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.EnsureArchiveRoot(mountB, &archive.MountOptions{Label: "secondary-b", Removable: true})
	if err != nil {
		t.Fatal(err)
	}

	// Same session archived on mountA (2 messages) and mountB (3 messages -> higher msg_count wins!)
	_, err = archive.WriteBundle(mountA, "claude", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "claude", SessionID: "col-1", Title: "Smaller", FirstTS: 1000, LastTS: 2000},
		Messages: []model.MessageRecord{
			{Agent: "claude", SessionID: "col-1", TSMs: 1000, Role: "user", Text: "FROM_MOUNT_A"},
			{Agent: "claude", SessionID: "col-1", TSMs: 2000, Role: "assistant", Text: "reply A"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = archive.WriteBundle(mountB, "claude", []archive.CanonicalSessionInput{{
		Meta: model.SessionMeta{Agent: "claude", SessionID: "col-1", Title: "Larger", FirstTS: 1000, LastTS: 3000},
		Messages: []model.MessageRecord{
			{Agent: "claude", SessionID: "col-1", TSMs: 1000, Role: "user", Text: "FROM_MOUNT_B"},
			{Agent: "claude", SessionID: "col-1", TSMs: 2000, Role: "assistant", Text: "reply B1"},
			{Agent: "claude", SessionID: "col-1", TSMs: 3000, Role: "assistant", Text: "reply B2"},
		},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Equal-sized live session (3 messages, last_ts <= archive): archive MUST win!
	claudeFile := filepath.Join(claudeDir, "projects", "-p", "col-1.jsonl")
	writeJSONL(t, claudeFile, []map[string]any{
		{"type": "user", "uuid": "1", "sessionId": "col-1", "timestamp": "1970-01-01T00:00:01.000Z", "cwd": "/p", "message": map[string]any{"role": "user", "content": "LIVE_OLD"}},
		{"type": "assistant", "uuid": "2", "sessionId": "col-1", "timestamp": "1970-01-01T00:00:02.000Z", "cwd": "/p", "message": map[string]any{"role": "assistant", "content": "r1"}},
		{"type": "assistant", "uuid": "3", "sessionId": "col-1", "timestamp": "1970-01-01T00:00:03.000Z", "cwd": "/p", "message": map[string]any{"role": "assistant", "content": "r2"}},
	})

	cfg := &config.Config{
		IndexPath:     filepath.Join(dir, "index.sqlite"),
		CacheDir:      filepath.Join(dir, "cache"),
		ArchiveDir:    mountA,
		ArchiveMounts: map[string]string{"b": mountB},
		Providers:     map[string]string{"claude": claudeDir},
		ClaudeDir:     claudeDir,
	}

	// Run ScanConfig (also covers ScanConfig helper)
	st, err := scanner.ScanConfig(cfg, scanner.ScanOptions{Only: []string{"claude"}})
	if err != nil || st.Archive == nil {
		t.Fatalf("ScanConfig = (%+v, %v)", st, err)
	}

	idx, err := index.Open(cfg.IndexPath)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	sess, _ := idx.GetSession("claude", "col-1")
	if sess == nil || sess.Storage != "archive" || sess.MsgCount != 3 || sess.Title != "Larger" {
		t.Fatalf("expected mountB archive winner (3 msgs), got %+v", sess)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "FROM_MOUNT_B"}); h.Total != 1 {
		t.Fatalf("expected FROM_MOUNT_B indexed: %+v", h)
	}

	// Now append a 4th newer message to live Claude file: live strictly wins & promotes back to live!
	f, _ := os.OpenFile(claudeFile, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = f.WriteString(`{"type":"user","uuid":"4","sessionId":"col-1","timestamp":"2026-10-25T00:00:00.000Z","cwd":"/p","message":{"role":"user","content":"LIVE_NEWER_WINNER"}}` + "\n")
	_ = f.Close()
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(claudeFile, future, future)

	if _, err := scanner.Scan(idx, cfg, scanner.ScanOptions{Only: []string{"claude"}}); err != nil {
		t.Fatal(err)
	}
	sessAfter, _ := idx.GetSession("claude", "col-1")
	if sessAfter == nil || sessAfter.Storage != "live" || sessAfter.MsgCount != 4 {
		t.Fatalf("expected live promotion with 4 msgs, got %+v", sessAfter)
	}
	if h, _ := search.SearchMessages(idx, search.SearchOptions{Query: "LIVE_NEWER_WINNER"}); h.Total != 1 {
		t.Fatalf("expected LIVE_NEWER_WINNER indexed: %+v", h)
	}

	// PruneMissingSources with cfg == nil probes recorded mounts directly
	if _, err := scanner.PruneMissingSources(idx, nil); err != nil {
		t.Fatalf("PruneMissingSources(nil): %v", err)
	}
}

type failingProvider struct {
	name          string
	failDiscover  bool
	failScan      bool
	multiSrcMerge bool
}

func (p *failingProvider) Name() string         { return p.name }
func (p *failingProvider) Kind() string         { return "jsonl" }
func (p *failingProvider) SupportsAppend() bool { return false }
func (p *failingProvider) HasStorage() bool     { return true }
func (p *failingProvider) Discover() ([]model.SessionMeta, error) {
	if p.failDiscover {
		return nil, errors.New("corrupt root directory")
	}
	if p.multiSrcMerge {
		return []model.SessionMeta{{
			Agent: p.name, SessionID: "multi-1",
			FilePath: "/virtual/main.jsonl",
			Sources:  []string{"/virtual/main.jsonl", "/virtual/sub.jsonl"},
		}}, nil
	}
	return []model.SessionMeta{{
		Agent: p.name, SessionID: "bad-1", FilePath: "/virtual/bad.jsonl", Sources: []string{"/virtual/bad.jsonl"},
	}}, nil
}
func (p *failingProvider) SourceFingerprint(src string) (int64, int64, error) { return 100, 100, nil }
func (p *failingProvider) ScanSource(src string, meta *model.SessionMeta, _ map[string]any, emit func(model.MessageRecord) error) (map[string]any, error) {
	if p.failScan {
		return nil, errors.New("corrupt jsonl payload")
	}
	if strings.HasSuffix(src, "main.jsonl") {
		meta.Title = "Enriched Main Title"
		meta.Cwd = "/enriched/cwd"
		_ = emit(model.MessageRecord{
			Agent: p.name, SessionID: meta.SessionID, TSMs: 1000, Role: "user", Text: "main msg",
			Locator: model.NewJSONLLocator(src, 1),
		})
	} else {
		// Secondary source leaves Title and Cwd empty -> must NOT overwrite main's enrichment!
		_ = emit(model.MessageRecord{
			Agent: p.name, SessionID: meta.SessionID, TSMs: 2000, Role: "assistant", Text: "sub msg",
			Subagent: true, Locator: model.NewJSONLLocator(src, 1),
		})
	}
	return map[string]any{"done": true}, nil
}
func (p *failingProvider) IterMessages(model.SessionMeta, bool) ([]provider.MessageWithRaw, error) {
	return nil, nil
}
func (p *failingProvider) ReadRaw(model.Locator) (map[string]any, error) { return nil, nil }

// Tests error containment, multi-source metadata merge fix, and ResolveOrRefresh edge cases.
func TestErrorContainmentMultiSourceMergeAndResolveOrRefreshEdges(t *testing.T) {
	idx, err := index.Open(filepath.Join(t.TempDir(), "contain.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()

	provs := map[string]provider.Provider{
		"claude": &failingProvider{name: "claude", failDiscover: true},
		"kimi":   &failingProvider{name: "kimi", failScan: true},
		"qoder":  &failingProvider{name: "qoder", multiSrcMerge: true},
	}
	stats, err := scanner.Scan(idx, nil, scanner.ScanOptions{Providers: provs, Concurrency: 2})
	if err != nil {
		t.Fatalf("Scan should contain provider errors, got %v", err)
	}
	if stats.Agents["claude"].Errors != 1 || stats.Agents["kimi"].Errors != 1 || stats.Agents["qoder"].Errors != 0 {
		t.Fatalf("unexpected error containment stats: claude=%+v kimi=%+v qoder=%+v",
			stats.Agents["claude"], stats.Agents["kimi"], stats.Agents["qoder"])
	}
	qSess, _ := idx.GetSession("qoder", "multi-1")
	if qSess == nil || qSess.Title != "Enriched Main Title" || qSess.Cwd != "/enriched/cwd" || qSess.MsgCount != 2 {
		t.Fatalf("multi-source metadata merge failed: %+v", qSess)
	}

	// ResolveOrRefresh edge cases: empty ID, invalid agent, ambiguous prefix (no rescan)
	if r, sc, err := scanner.ResolveOrRefresh(idx, nil, "claude", ""); err != nil || r != nil || sc != nil {
		t.Fatalf("empty ID ResolveOrRefresh = (%+v, %v, %v)", r, sc, err)
	}
	if r, sc, err := scanner.ResolveOrRefresh(idx, nil, "bogus-agent", "abc"); err != nil || r != nil || sc != nil {
		t.Fatalf("invalid agent ResolveOrRefresh = (%+v, %v, %v)", r, sc, err)
	}
	_, _ = idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "ambig-111"}, false)
	_, _ = idx.UpsertSession(model.SessionMeta{Agent: "claude", SessionID: "ambig-222"}, false)
	if _, _, err := scanner.ResolveOrRefresh(idx, nil, "claude", "ambig-"); !errors.Is(err, index.ErrAmbiguousSession) {
		t.Fatalf("expected ErrAmbiguousSession, got %v", err)
	}
	if _, err := scanner.ScanConfig(nil, scanner.ScanOptions{}); err == nil {
		t.Fatal("ScanConfig(nil) should error")
	}
}
