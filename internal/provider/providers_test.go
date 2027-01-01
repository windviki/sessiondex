package provider

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	_ "github.com/mattn/go-sqlite3"

	"github.com/windviki/sessiondex/internal/model"
)

const (
	fixtureT0 int64 = 1730000000000
	fixtureT1 int64 = fixtureT0 + 726*86400*1000
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n")
}

func writeJSONL(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	var buf bytes.Buffer
	for _, r := range records {
		buf.Write(mustJSON(t, r))
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func appendJSONL(t *testing.T, path string, records []map[string]any) {
	t.Helper()
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open append %s: %v", path, err)
	}
	defer fh.Close()
	for _, r := range records {
		if _, err := fh.Write(append(mustJSON(t, r), '\n')); err != nil {
			t.Fatalf("append %s: %v", path, err)
		}
	}
}

func writeZstJSONL(t *testing.T, path string, records []map[string]any, multiFrame bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	defer enc.Close()

	var out bytes.Buffer
	if multiFrame && len(records) >= 2 {
		var f1, f2 bytes.Buffer
		for _, r := range records[:2] {
			f1.Write(mustJSON(t, r))
			f1.WriteByte('\n')
		}
		for _, r := range records[2:] {
			f2.Write(mustJSON(t, r))
			f2.WriteByte('\n')
		}
		out.Write(enc.EncodeAll(f1.Bytes(), nil))
		out.Write(enc.EncodeAll(f2.Bytes(), nil))
	} else {
		var raw bytes.Buffer
		for _, r := range records {
			raw.Write(mustJSON(t, r))
			raw.WriteByte('\n')
		}
		out.Write(enc.EncodeAll(raw.Bytes(), nil))
	}
	if err := os.WriteFile(path, out.Bytes(), 0o644); err != nil {
		t.Fatalf("write zst %s: %v", path, err)
	}
}

type builtFixtures struct {
	opts        Options
	claude      map[string]string
	qoder       map[string]string
	kimi        map[string]string
	dsh         map[string]string
	zcode       map[string]string
	opencode    map[string]string
	antigravity map[string]string
	copilot     map[string]string
}

func buildAllFixtures(t *testing.T) builtFixtures {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "agents")
	cacheDir := filepath.Join(tmp, "cache")

	opts := Options{
		HomeDir:        filepath.Join(tmp, "home"),
		CacheDir:       cacheDir,
		ClaudeDir:      filepath.Join(root, "claude"),
		ZCodeDB:        filepath.Join(root, "zcode", "db.sqlite"),
		KimiDir:        filepath.Join(root, "kimi"),
		DSHDir:         filepath.Join(root, "dsh"),
		QoderDir:       filepath.Join(root, "qoder"),
		OpenCodeDB:     filepath.Join(root, "opencode", "opencode.db"),
		AntigravityDir: filepath.Join(root, "antigravity"),
		CopilotDir:     filepath.Join(root, "copilot"),
	}

	return builtFixtures{
		opts:        opts,
		claude:      buildClaudeFixture(t, root),
		qoder:       buildQoderFixture(t, root),
		kimi:        buildKimiFixture(t, root),
		dsh:         buildDSHFixture(t, root),
		zcode:       buildZCodeFixture(t, root),
		opencode:    buildOpenCodeFixture(t, root),
		antigravity: buildAntigravityFixture(t, root),
		copilot:     buildCopilotFixture(t, root),
	}
}

func buildClaudeFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	sid := "11111111-aaaa-4bbb-8ccc-000000000001"
	mainPath := filepath.Join(root, "claude", "projects", "-home-user-proj", sid+".jsonl")
	longTail := "背景说明。" + strings.Repeat("填充内容。", 500) + "收尾：TAILMARKER7f3a 出现在消息末尾。"
	toolOutput := "OUTNEAR3c1d 起始输出\n" + strings.Repeat("y", 1500) + "\n深处的 OUTFAR9d31 标记\n" + strings.Repeat("z", 200)

	writeJSONL(t, mainPath, []map[string]any{
		{
			"type": "user", "uuid": "u1", "sessionId": sid,
			"timestamp": "2026-10-20T10:00:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "user", "content": "帮我优化 ch011 模块的启动速度"},
		},
		{
			"type": "assistant", "uuid": "a1", "sessionId": sid,
			"timestamp": "2026-10-20T10:00:05.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "assistant", "model": "claude-test-1",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "先查看 ch011 的配置"},
					map[string]any{"type": "text", "text": "我先看看启动日志"},
					map[string]any{"type": "tool_use", "id": "call_01", "name": "Bash", "input": map[string]any{"command": "cat ch011.log | head -50"}},
				},
			},
		},
		{
			"type": "user", "uuid": "u2", "sessionId": sid,
			"timestamp": "2026-10-20T10:00:06.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_01", "content": "boot ok"},
				},
			},
		},
		{
			"type": "user", "uuid": "u3", "sessionId": sid,
			"timestamp": "2026-10-20T10:05:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{"role": "user", "content": longTail},
		},
		{
			"type": "assistant", "uuid": "a2", "sessionId": sid,
			"timestamp": "2026-10-20T10:05:05.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "assistant", "model": "claude-test-1",
				"content": []any{
					map[string]any{"type": "text", "text": "搜索输出标记"},
					map[string]any{"type": "tool_use", "id": "call_t1", "name": "Grep", "input": map[string]any{"pattern": "MARKER"}},
				},
			},
		},
		{
			"type": "user", "uuid": "u4", "sessionId": sid,
			"timestamp": "2026-10-20T10:05:06.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_t1", "content": toolOutput},
				},
			},
		},
	})

	subPath := filepath.Join(root, "claude", "projects", "-home-user-proj", sid, "subagents", "agent-deadbeefdeadbeef.jsonl")
	writeJSONL(t, subPath, []map[string]any{
		{
			"type": "assistant", "uuid": "s1", "sessionId": sid, "isSidechain": true,
			"timestamp": "2026-10-20T10:01:00.000Z", "cwd": "/home/user/proj",
			"message": map[string]any{
				"role":    "assistant",
				"content": []any{map[string]any{"type": "text", "text": "subagent 搜索结果汇总"}},
			},
		},
	})
	return map[string]string{"session_id": sid, "main": mainPath, "sub": subPath}
}

func buildQoderFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	sid := "22222222-aaaa-4bbb-8ccc-000000000002"
	mainPath := filepath.Join(root, "qoder", "projects", "-home-user-shop", sid+".jsonl")
	writeJSONL(t, mainPath, []map[string]any{
		{"type": "workspace-directories", "sessionId": sid, "directories": []any{"/home/user/shop"}},
		{
			"type": "user", "uuid": "q1", "sessionId": sid,
			"timestamp": "2026-10-21T08:30:00.000Z", "cwd": "/home/user/shop",
			"message": map[string]any{"role": "user", "content": "给购物车加个优惠券入口"},
		},
		{
			"type": "assistant", "uuid": "q2", "sessionId": sid,
			"timestamp": "2026-10-21T08:30:10.000Z", "cwd": "/home/user/shop",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "text", "text": "好的，先看下组件结构"},
					map[string]any{"type": "tool_use", "id": "call_q1", "name": "EnterWorktree", "input": map[string]any{"name": "coupon-feature"}},
				},
			},
		},
	})
	return map[string]string{"session_id": sid, "main": mainPath}
}

func buildKimiFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	sid := "session_33333333-aaaa-4bbb-8ccc-000000000003"
	sessDir := filepath.Join(root, "kimi", "sessions", "wd_user_90ab", sid)
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{
		"id": sid, "version": 2, "cwd": "/home/user/kimi-demo",
		"createdAt": fixtureT0, "updatedAt": fixtureT0 + 60000,
		"agents": map[string]any{
			"main":     map[string]any{"type": "main"},
			"agent-35": map[string]any{"type": "sub", "parentAgentId": "main"},
		},
	}
	if err := os.WriteFile(filepath.Join(sessDir, "state.json"), mustJSON(t, state), 0o644); err != nil {
		t.Fatal(err)
	}
	writeJSONL(t, filepath.Join(sessDir, "agents", "main", "wire.jsonl"), []map[string]any{
		{"type": "metadata", "protocol_version": "1.5", "created_at": fixtureT0},
		{
			"type": "agent.message.appended", "agentId": "main", "time": fixtureT0 + 1000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:01.000Z", "userMessageId": "msg_u1",
				"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "统计 vBookmarks 的书签数量"}}},
			},
		},
		{"type": "llm.request", "agentId": "main", "provider": "openai", "model": "kimi-test-1", "modelAlias": "kimi-code/k9", "time": fixtureT0 + 1500},
		{
			"type": "agent.message.appended", "agentId": "main", "time": fixtureT0 + 2000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:02.000Z",
				"message": map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "think", "think": "需要读取数据库"},
						map[string]any{"type": "text", "text": "我来查询书签表"},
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
	writeJSONL(t, filepath.Join(sessDir, "agents", "agent-35", "wire.jsonl"), []map[string]any{
		{
			"type": "agent.message.appended", "agentId": "agent-35", "time": fixtureT0 + 9000,
			"message": map[string]any{
				"tracked": true, "createdAt": "2026-10-22T03:00:09.000Z",
				"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "子代理完成检索 ch011"}}},
			},
		},
	})
	return map[string]string{"session_id": sid, "dir": sessDir}
}

func buildDSHFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	sid := "44444444-aaaa-4bbb-8ccc-000000000004"
	f := filepath.Join(root, "dsh", "sessions", "--home-user-dsh-proj", "session-"+sid, "session.v4.jsonl.zstd")
	records := []map[string]any{
		{"type": "session", "version": 4, "id": sid, "createdAt": fixtureT0, "cwd": "/home/user/dsh-proj", "origin": "main"},
		{"type": "request/header", "seq": 0, "time": fixtureT0 + 400, "data": map[string]any{"header": map[string]any{"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-test-1"}}}},
		{"type": "user/message", "seq": 1, "time": fixtureT0 + 500, "data": map[string]any{"content": []any{map[string]any{"type": "text", "text": "重构 deploy 脚本"}}}},
		{
			"type": "assistant/message", "seq": 2, "time": fixtureT0 + 1500,
			"data": map[string]any{
				"turn": 1, "step": 1,
				"message": map[string]any{
					"role":   "assistant",
					"source": map[string]any{"kind": "model", "provider": "deepseek-official", "model": "deepseek-test-1"},
					"content": []any{
						map[string]any{"type": "reasoning", "text": "先读脚本"},
						map[string]any{"type": "text", "text": "读取 deploy.sh 中"},
						map[string]any{"type": "tool-call", "id": "call_d1", "name": "bash", "arguments": `{"command":"cat deploy.sh"}`},
					},
				},
			},
		},
		{
			"type": "tool/result", "seq": 3, "time": fixtureT0 + 2000,
			"data": map[string]any{
				"message": map[string]any{
					"role": "tool", "toolCallId": "call_d1",
					"content": []any{map[string]any{"type": "text", "text": "#!/bin/bash\necho deploy"}},
				},
			},
		},
	}
	writeZstJSONL(t, f, records, true)
	return map[string]string{"session_id": "session-" + sid, "file": f}
}

func buildSQLiteAgentFixture(t *testing.T, dbPath, sessID, cwd, extraColDef, extraColName, extraColVal, msgID, subSessID string) map[string]string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	schema := `
		CREATE TABLE session(
			id TEXT PRIMARY KEY, directory TEXT, title TEXT,
			time_created INTEGER, time_updated INTEGER ` + extraColDef + `
		);
		CREATE TABLE message(
			id TEXT PRIMARY KEY, session_id TEXT,
			data TEXT, time_created INTEGER
		);
		CREATE TABLE part(
			id INTEGER PRIMARY KEY AUTOINCREMENT, message_id TEXT, data TEXT
		);`
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	insertSess := "INSERT INTO session(id, directory, title, time_created, time_updated"
	vals := " VALUES(?,?,?,?,?"
	if extraColName != "" {
		insertSess += ", " + extraColName
		vals += ", " + extraColVal
	}
	insertSess += ")" + vals + ")"

	if _, err := db.Exec(insertSess, sessID, cwd, "数据库会话标题", fixtureT0, fixtureT0+9000); err != nil {
		t.Fatal(err)
	}
	msg1Data := string(mustJSON(t, map[string]any{
		"role": "user", "time": map[string]any{"created": fixtureT0 + 100},
		"contextSnapshot": map[string]any{"envInfo": map[string]any{"cwd": cwd}},
	}))
	msg2Data := string(mustJSON(t, map[string]any{
		"role": "assistant", "time": map[string]any{"created": fixtureT0 + 900},
		"path": map[string]any{"cwd": cwd}, "modelId": "GLM-test-1",
	}))
	if _, err := db.Exec("INSERT INTO message(id, session_id, data, time_created) VALUES(?,?,?,?)", msgID, sessID, msg1Data, fixtureT0+100); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO message(id, session_id, data, time_created) VALUES(?,?,?,?)", msgID+"b", sessID, msg2Data, fixtureT0+900); err != nil {
		t.Fatal(err)
	}
	parts := []struct {
		mid  string
		data map[string]any
	}{
		{msgID, map[string]any{"type": "text", "text": "查询今天的构建失败原因"}},
		{msgID + "b", map[string]any{"type": "reasoning", "text": "查看 CI 日志"}},
		{msgID + "b", map[string]any{
			"type": "tool", "callID": "call_z1", "tool": "Read",
			"state": map[string]any{"status": "completed", "input": map[string]any{"filePath": "/home/user/ci.log"}, "output": "ERROR at ch011"},
		}},
		{msgID + "b", map[string]any{"type": "text", "text": "找到 ch011 的报错了"}},
	}
	for _, pt := range parts {
		if _, err := db.Exec("INSERT INTO part(message_id, data) VALUES(?,?)", pt.mid, string(mustJSON(t, pt.data))); err != nil {
			t.Fatal(err)
		}
	}
	if subSessID != "" {
		if _, err := db.Exec(insertSess, subSessID, cwd, "", fixtureT0, fixtureT0+9500); err != nil {
			t.Fatal(err)
		}
		subMsg := msgID + "-sub"
		subData := string(mustJSON(t, map[string]any{
			"role": "user", "time": map[string]any{"created": fixtureT0 + 1000},
			"path": map[string]any{"cwd": cwd},
		}))
		if _, err := db.Exec("INSERT INTO message(id, session_id, data, time_created) VALUES(?,?,?,?)", subMsg, subSessID, subData, fixtureT0+1000); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO part(message_id, data) VALUES(?,?)", subMsg, string(mustJSON(t, map[string]any{"type": "text", "text": "子代理专用标记 zqxsub"}))); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{"session_id": sessID, "db": dbPath}
}

func buildZCodeFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	db := filepath.Join(root, "zcode", "db.sqlite")
	return buildSQLiteAgentFixture(
		t, db,
		"sess_55555555-aaaa-4bbb-8ccc-000000000005",
		"/home/user/zcode-work",
		", task_type TEXT", "task_type", "'interactive'",
		"msg_abcdef12_1",
		"sess_subagent_agent_66666666-aaaa-4bbb-8ccc-000000000006",
	)
}

func buildOpenCodeFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	db := filepath.Join(root, "opencode", "opencode.db")
	return buildSQLiteAgentFixture(
		t, db,
		"ses_77777777aaaaHHZY",
		"/home/user/oc-project",
		", parent_id TEXT", "parent_id", "NULL",
		"msg_88888888_1",
		"",
	)
}

func buildAntigravityFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	sid := "99999999-aaaa-4bbb-8ccc-000000000001"
	judge := "99999999-aaaa-4bbb-8ccc-000000000002"
	base := filepath.Join(root, "antigravity")

	step := func(index int, source, kind, at string, extra map[string]any) map[string]any {
		m := map[string]any{
			"step_index": index, "source": source, "type": kind,
			"status": "DONE", "created_at": at,
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	transcript := func(conv string) string {
		return filepath.Join(base, "brain", conv, ".system_generated", "logs", "transcript_full.jsonl")
	}

	mainPath := transcript(sid)
	writeJSONL(t, mainPath, []map[string]any{
		step(0, "USER_EXPLICIT", "USER_INPUT", "2026-10-23T09:00:00Z", map[string]any{
			"content": "<USER_REQUEST>\n统计 agycover 模块的测试覆盖率\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-10-23T09:00:00Z.\n</ADDITIONAL_METADATA>",
		}),
		step(1, "SYSTEM_SDK", "SYSTEM_MESSAGE", "2026-10-23T09:00:01Z", map[string]any{
			"content": "<SYSTEM_MESSAGE>\n[agentbus] You are 'brisk-otter' [antigravity] ...\n</SYSTEM_MESSAGE>",
		}),
		step(2, "MODEL", "PLANNER_RESPONSE", "2026-10-23T09:00:02Z", map[string]any{
			"model": "gemini-test-high", "input_tokens": 10, "cache_read_tokens": 0, "output_tokens": 5,
			"thinking": "先看覆盖率报告",
			"tool_calls": []any{
				map[string]any{"name": "read_file", "args": map[string]any{"Path": "/home/user/agy-proj/coverage.txt"}},
				map[string]any{"name": "run_command", "args": `{"CommandLine":"pytest agycover --cov","WaitMsBeforeAsync":5000}`},
			},
		}),
		step(3, "MODEL", "GENERIC", "2026-10-23T09:00:03Z", map[string]any{
			"content": "Showing lines 1-12 of 12\n覆盖率 AGYNEAR4b1c 为 61%",
		}),
		step(4, "MODEL", "GENERIC", "2026-10-23T09:00:04Z", map[string]any{
			"content": "Command exited with code 0.\n\nCommand output:\nAGYOUT7e2a passed",
		}),
		step(5, "MODEL", "PLANNER_RESPONSE", "2026-10-23T09:00:05Z", map[string]any{
			"model": "gemini-test-high", "input_tokens": 20, "cache_read_tokens": 10, "output_tokens": 9,
			"content": "覆盖率 61%，建议补 AGYFINAL9d3f 用例。",
		}),
	})

	subPath := transcript(judge)
	writeJSONL(t, subPath, []map[string]any{
		step(0, "SYSTEM_SDK", "SYSTEM_MESSAGE", "2026-10-23T09:05:00Z", map[string]any{
			"content": "<SYSTEM_MESSAGE>\n[agentbus] You are 'calm-heron' [antigravity] ...\n</SYSTEM_MESSAGE>",
		}),
		step(1, "SYSTEM", "SYSTEM_MESSAGE", "2026-10-23T09:05:01Z", map[string]any{
			"content": "The following is a <SYSTEM_MESSAGE> not actually sent by the user. ...\n\n<SYSTEM_MESSAGE>\n[Message] timestamp=2026-10-23T09:05:00Z sender=" + sid + " priority=MESSAGE_PRIORITY_HIGH content=评审包：/home/user/agy-proj/packet.md；只写报告文件。\n</SYSTEM_MESSAGE>",
		}),
		step(2, "MODEL", "PLANNER_RESPONSE", "2026-10-23T09:05:02Z", map[string]any{
			"model": "gemini-test-high", "input_tokens": 30, "cache_read_tokens": 0, "output_tokens": 4,
			"thinking":   "Read the packet",
			"tool_calls": []any{map[string]any{"name": "read_file", "args": map[string]any{"Path": "/home/user/agy-proj/packet.md"}}},
		}),
		step(3, "MODEL", "GENERIC", "2026-10-23T09:05:03Z", map[string]any{"content": "AGYJUDGE5d0a packet body"}),
	})

	annDir := filepath.Join(base, "annotations")
	if err := os.MkdirAll(annDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(annDir, sid+".pbtxt"), []byte(`title:"Coverage Review (annotation)"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, conv := range []string{sid, judge} {
		convDB := filepath.Join(base, "conversations", conv+".db")
		if err := os.MkdirAll(filepath.Dir(convDB), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(convDB, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	sumDB := filepath.Join(base, "conversation_summaries.db")
	db, err := sql.Open("sqlite3", sumDB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id text, title text, workspace_uris text, parent_conversation_id text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?)`, sid, "Coverage Review", `["file:///home/user/agy-proj"]`, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?)`, judge, "", `["file:///home/user/agy-proj"]`, sid); err != nil {
		t.Fatal(err)
	}

	return map[string]string{"session_id": sid, "judge_id": judge, "main": mainPath, "sub": subPath, "db": sumDB}
}

func buildCopilotFixture(t *testing.T, root string) map[string]string {
	t.Helper()
	base := filepath.Join(root, "copilot")
	sid := "66666666-aaaa-4bbb-8ccc-000000000006"
	stateSID := "77777777-aaaa-4bbb-8ccc-000000000007"
	cwd := "/home/user/copilot-proj"

	ws := filepath.Join(base, "workspaceStorage", "abc123")
	chat := filepath.Join(ws, "chatSessions", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(chat), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "workspace.json"), mustJSON(t, map[string]any{"folder": "file:///home/user/copilot-proj"}), 0o644); err != nil {
		t.Fatal(err)
	}
	settings := map[string]any{"path": "/home/user/copilot-proj/settings.json", "scheme": "file"}
	writeJSONL(t, chat, []map[string]any{
		{
			"kind": 0,
			"v": map[string]any{
				"version": 3, "creationDate": fixtureT1 - 1000, "customTitle": "Copilot 配置检查", "sessionId": sid,
				"requests": []any{
					map[string]any{
						"requestId": "request_1", "timestamp": fixtureT1, "modelId": "copilot-test-model",
						"message": map[string]any{"text": "检查 copilotmarker 配置"},
						"response": []any{
							map[string]any{"kind": "thinking", "value": "先看配置文件", "id": "th1"},
							map[string]any{"kind": "thinking", "value": "", "id": "th1"},
							map[string]any{"value": "我先检查 copilotmarker 的配置。 "},
							map[string]any{
								"kind": "toolInvocationSerialized", "toolId": "copilot_readFile", "toolCallId": "call_c1",
								"invocationMessage": map[string]any{
									"value": "Reading [](file:///home/user/copilot-proj/settings.json)",
									"uris":  map[string]any{"file:///home/user/copilot-proj/settings.json": settings},
								},
								"pastTenseMessage": map[string]any{"value": "Read [](file:///home/user/copilot-proj/settings.json)"},
								"isComplete":       true,
							},
							map[string]any{
								"kind": "toolInvocationSerialized", "toolId": "run_in_terminal", "toolCallId": "call_c2",
								"invocationMessage": map[string]any{"value": "Running `pytest copilotmarker`"},
								"isComplete":        false,
							},
						},
					},
				},
			},
		},
		{
			"kind": 2, "k": []any{"requests", 0, "response"},
			"v": []any{
				map[string]any{
					"kind": "toolInvocationSerialized", "toolId": "run_in_terminal", "toolCallId": "call_c2",
					"invocationMessage": map[string]any{"value": "Running `pytest copilotmarker`"},
					"pastTenseMessage":  map[string]any{"value": "Ran `pytest copilotmarker`"},
					"isComplete":        true, "completedAt": fixtureT1 + 5000,
					"toolSpecificData": map[string]any{
						"kind":                  "terminal",
						"commandLine":           map[string]any{"original": "pytest copilotmarker", "forDisplay": "pytest copilotmarker"},
						"cwd":                   map[string]any{"path": cwd, "scheme": "file"},
						"terminalCommandState":  map[string]any{"exitCode": 0},
						"terminalCommandOutput": map[string]any{"text": "COPILOTOUT 3 passed"},
					},
				},
				map[string]any{"kind": "thinking", "value": "现在总结", "id": "th2"},
				map[string]any{"value": "配置检查完成：COPILOTTEXT 一切正常。"},
			},
		},
		{
			"kind": 2, "k": []any{"requests"},
			"v": []any{
				map[string]any{
					"requestId": "request_2", "timestamp": fixtureT1 + 60000, "modelId": "copilot-test-model",
					"message": map[string]any{"text": "第二个问题 secondprompt"},
					"response": []any{
						map[string]any{
							"kind": "toolInvocationSerialized", "toolId": "runSubagent", "toolCallId": "call_sub",
							"invocationMessage": map[string]any{"value": "检查子任务"},
							"isComplete":        true,
							"toolSpecificData": map[string]any{
								"kind": "subagent", "description": "探索", "agentName": "Explore", "prompt": "检查 subagent marker",
							},
						},
						map[string]any{"value": "第二轮的回复 SECONDTEXT"},
					},
				},
			},
		},
	})

	stateDir := filepath.Join(base, "session-state", stateSID)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "workspace.yaml"), []byte(
		"id: 77777777-aaaa-4bbb-8ccc-000000000007\n"+
			"cwd: /home/user/copilot-cli-proj\n"+
			"name: Copilot state session\n"+
			"created_at: 2026-10-23T10:00:00.000Z\n"+
			"updated_at: 2026-10-23T10:05:00.000Z\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	evPath := filepath.Join(stateDir, "events.jsonl")
	writeJSONL(t, evPath, []map[string]any{
		{
			"type": "session.start", "timestamp": "2026-10-23T10:00:00.000Z",
			"data": map[string]any{"sessionId": stateSID, "selectedModel": "copilot-state-model", "context": map[string]any{"cwd": "/home/user/copilot-cli-proj"}},
		},
		{
			"type": "user.message", "timestamp": "2026-10-23T10:00:01.000Z",
			"data": map[string]any{
				"content":            "检查 stateeventsmarker 配置",
				"transformedContent": "<system_reminder>noise</system_reminder>\n检查 stateeventsmarker 配置",
			},
		},
		{
			"type": "assistant.message", "timestamp": "2026-10-23T10:00:02.000Z",
			"data": map[string]any{
				"model": "copilot-state-model", "content": "读取 stateeventsmarker 状态中", "reasoningText": "STATE_THINK",
				"toolRequests": []any{map[string]any{"toolCallId": "call_s1", "name": "view", "arguments": map[string]any{"path": "/home/user/copilot-cli-proj/a.py"}}},
			},
		},
		{
			"type": "tool.execution_complete", "timestamp": "2026-10-23T10:00:03.000Z",
			"data": map[string]any{"toolCallId": "call_s1", "success": true, "result": map[string]any{"content": "STATEOUT file content"}},
		},
		{
			"type": "assistant.message", "timestamp": "2026-10-23T10:00:04.000Z",
			"data": map[string]any{"model": "copilot-state-model", "content": "STATE_FINAL 完成"},
		},
	})

	return map[string]string{
		"session_id":       sid,
		"state_session_id": stateSID,
		"chat":             chat,
		"state_events":     evPath,
		"cwd":              cwd,
		"state_cwd":        "/home/user/copilot-cli-proj",
	}
}

func scanCollect(t *testing.T, p Provider, path string, meta *model.SessionMeta, state map[string]any) ([]model.MessageRecord, map[string]any) {
	t.Helper()
	var out []model.MessageRecord
	newState, err := p.ScanSource(path, meta, state, func(rec model.MessageRecord) error {
		out = append(out, rec)
		return nil
	})
	if err != nil {
		t.Fatalf("%s ScanSource(%s): %v", p.Name(), path, err)
	}
	return out, newState
}

func TestAllProvidersDiscovered(t *testing.T) {
	fx := buildAllFixtures(t)
	provs := BuildProviders(fx.opts)
	if len(provs) != 8 {
		t.Fatalf("got %d providers, want 8: %v", len(provs), provs)
	}
	for _, agent := range model.Agents {
		p, ok := provs[agent]
		if !ok {
			t.Fatalf("missing provider %q", agent)
		}
		sessions, err := p.Discover()
		if err != nil {
			t.Fatalf("%s Discover: %v", agent, err)
		}
		if len(sessions) == 0 {
			t.Fatalf("%s found no sessions", agent)
		}
	}
}

func TestClaudeParseAndIterMessages(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts)["claude"]
	metas, err := p.Discover()
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) != 1 {
		t.Fatalf("len(metas) = %d, want 1", len(metas))
	}
	meta := metas[0]
	if meta.SessionID != fx.claude["session_id"] || len(meta.Sources) != 2 {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	out, _ := scanCollect(t, p, meta.Sources[0], &meta, nil)
	roles := make([]string, len(out))
	for i, m := range out {
		roles[i] = m.Role
	}
	wantRoles := []string{"user", "assistant", "user", "assistant"}
	if strings.Join(roles, ",") != strings.Join(wantRoles, ",") {
		t.Fatalf("roles = %v, want %v", roles, wantRoles)
	}
	if !strings.Contains(out[0].Text, "ch011") || out[0].Cwd != "/home/user/proj" {
		t.Fatalf("unexpected user msg: %+v", out[0])
	}
	if !strings.HasPrefix(out[1].Reasoning, "先查看") || out[1].Model != "claude-test-1" || out[1].Tools[0].Name != "Bash" || !strings.Contains(out[1].Tools[0].InputSummary, "ch011.log") || out[1].Locator.Line != 2 {
		t.Fatalf("unexpected assistant msg: %+v", out[1])
	}
	if !strings.Contains(out[3].Tools[0].Output, "OUTNEAR3c1d") || !strings.Contains(out[3].Tools[0].Output, "OUTFAR9d31") {
		t.Fatalf("tool output not attached: %+v", out[3].Tools[0])
	}

	subOut, _ := scanCollect(t, p, meta.Sources[1], &meta, nil)
	if len(subOut) == 0 || !subOut[0].Subagent {
		t.Fatalf("expected subagent message, got %+v", subOut)
	}

	raw, err := p.ReadRaw(out[0].Locator)
	if err != nil {
		t.Fatal(err)
	}
	msgMap := raw["message"].(map[string]any)
	if !strings.HasPrefix(msgMap["content"].(string), "帮我优化") {
		t.Fatalf("unexpected raw content: %v", msgMap["content"])
	}

	// IterMessages attaches tool_result BEFORE returning records.
	recs, err := CollectMessages(p, meta)
	if err != nil {
		t.Fatal(err)
	}
	if recs[1].Role != "assistant" || recs[1].Tools[0].Output != "boot ok" || recs[1].Tools[0].ResultPreview != "boot ok" {
		t.Fatalf("iter_messages tool output not attached: %+v", recs[1])
	}
	inp, ok := recs[1].Tools[0].Input.(map[string]any)
	if !ok || inp["command"] != "cat ch011.log | head -50" {
		t.Fatalf("unexpected tool input: %#v", recs[1].Tools[0].Input)
	}
}

func TestQoderParse(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts)["qoder"]
	metas, err := p.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("qoder discover: %v %v", metas, err)
	}
	msgs, _ := scanCollect(t, p, metas[0].Sources[0], &metas[0], nil)
	if len(msgs) != 2 || msgs[0].Role != "user" || !strings.Contains(msgs[0].Text, "优惠券") || msgs[1].Tools[0].Name != "EnterWorktree" {
		t.Fatalf("unexpected qoder msgs: %+v", msgs)
	}
}

func TestKimiParseAndStepProtocolRewind(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts)["kimi"]
	metas, err := p.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("kimi discover: %v %v", metas, err)
	}
	meta := metas[0]
	if meta.Cwd != "/home/user/kimi-demo" {
		t.Fatalf("cwd = %q", meta.Cwd)
	}
	var mainSrc, subSrc string
	for _, s := range meta.Sources {
		if filepath.Base(filepath.Dir(s)) == "main" {
			mainSrc = s
		} else {
			subSrc = s
		}
	}
	out, _ := scanCollect(t, p, mainSrc, &meta, nil)
	if len(out) != 2 || out[0].Role != "user" || out[1].Role != "assistant" {
		t.Fatalf("unexpected kimi main out: %+v", out)
	}
	if !strings.Contains(out[0].Text, "vBookmarks") || out[1].Reasoning != "需要读取数据库" || out[1].Model != "kimi-code/k9" {
		t.Fatalf("unexpected kimi assistant: %+v", out[1])
	}
	if len(out[1].Tools) != 1 || out[1].Tools[0].Name != "Bash" || !strings.Contains(out[1].Tools[0].InputSummary, "sqlite3") {
		t.Fatalf("unexpected kimi tools: %+v", out[1].Tools)
	}
	subOut, _ := scanCollect(t, p, subSrc, &meta, nil)
	if len(subOut) != 1 || !subOut[0].Subagent || !strings.Contains(subOut[0].Text, "ch011") {
		t.Fatalf("unexpected kimi subagent: %+v", subOut)
	}
	recs, err := CollectMessages(p, meta)
	if err != nil {
		t.Fatal(err)
	}
	var foundPreview bool
	for _, r := range recs {
		if r.Role == "assistant" && len(r.Tools) > 0 && r.Tools[0].ResultPreview == "42 bookmarks" {
			foundPreview = true
		}
	}
	if !foundPreview {
		t.Fatalf("expected 42 bookmarks preview in %+v", recs)
	}
}

func TestKimiStepProtocolIncrementalRewindAndAbortedStep(t *testing.T) {
	tmp := t.TempDir()
	wire := filepath.Join(tmp, "agents", "main", "wire.jsonl")
	meta := model.SessionMeta{
		Agent: "kimi", SessionID: "kimi-v2", Cwd: "C:/work/kimi-v2",
		FilePath: wire, Sources: []string{wire},
	}
	ev := func(turnID, ltype string, extra map[string]any) map[string]any {
		e := map[string]any{"type": ltype, "turnId": turnID}
		for k, v := range extra {
			e[k] = v
		}
		return map[string]any{"type": "context.append_loop_event", "agentId": "main", "time": 1700000001000, "event": e}
	}

	writeJSONL(t, wire, []map[string]any{
		{"type": "profile.bind", "agentId": "main", "modelAlias": "kimi-v2-profile"},
		{"type": "context.append_message", "agentId": "main", "time": 1700000000000, "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "KIMIV2USER"}}}},
		ev("turn-1", "step.begin", map[string]any{"step": 1}),
		ev("turn-1", "content.part", map[string]any{"step": 1, "block": 0, "part": map[string]any{"type": "think", "think": "KIMIV2THINK"}}),
		ev("turn-1", "content.part", map[string]any{"step": 1, "block": 1, "part": map[string]any{"type": "text", "text": "KIMIV2TEXT"}}),
		ev("turn-1", "tool.call", map[string]any{"step": 1, "toolCallId": "call-v2-1", "name": "Bash", "args": map[string]any{"command": "pytest"}}),
	})

	kp := NewKimiProvider(tmp)
	out, state := scanCollect(t, kp, wire, &meta, nil)
	if len(out) != 1 || out[0].Role != "user" || out[0].Text != "KIMIV2USER" {
		t.Fatalf("unexpected initial scan: %+v", out)
	}
	if stateInt(state, "rewind_line") != 3 {
		t.Fatalf("rewind_line = %v, want 3", state["rewind_line"])
	}

	appendJSONL(t, wire, []map[string]any{
		ev("turn-1", "tool.result", map[string]any{"toolCallId": "call-v2-1", "result": map[string]any{"output": "KIMIV2OUTPUT"}}),
		ev("turn-1", "step.end", map[string]any{"step": 1, "model": "kimi-v2-model"}),
		ev("turn-1", "step.begin", map[string]any{"step": 2}),
		ev("turn-1", "tool.call", map[string]any{"step": 2, "toolCallId": "call-v2-2", "name": "Read", "args": map[string]any{"path": "C:/work/a.py"}}),
		ev("turn-1", "tool.result", map[string]any{"toolCallId": "call-v2-2", "result": map[string]any{"output": "KIMIV2TOOLOUTPUT"}}),
		ev("turn-1", "step.end", map[string]any{"step": 2, "model": "kimi-v2-model"}),
	})

	resumed, state := scanCollect(t, kp, wire, &meta, state)
	if len(resumed) != 2 {
		t.Fatalf("resumed len = %d, want 2", len(resumed))
	}
	if resumed[0].Text != "KIMIV2TEXT" || resumed[0].Reasoning != "KIMIV2THINK" || resumed[0].Model != "kimi-v2-model" || resumed[0].Tools[0].Output != "KIMIV2OUTPUT" {
		t.Fatalf("unexpected resumed[0]: %+v", resumed[0])
	}
	if resumed[1].Text != "" || resumed[1].Tools[0].Name != "Read" || resumed[1].Tools[0].Output != "KIMIV2TOOLOUTPUT" {
		t.Fatalf("unexpected resumed[1]: %+v", resumed[1])
	}
	if _, hasRewind := state["rewind_line"]; hasRewind {
		t.Fatalf("expected no rewind_line, got %v", state)
	}
	raw, err := kp.ReadRaw(resumed[0].Locator)
	if err != nil {
		t.Fatal(err)
	}
	if raw["event"].(map[string]any)["type"] != "step.begin" {
		t.Fatalf("unexpected raw event: %v", raw)
	}

	// Aborted step flushes on next user turn and preserves model across resume.
	wire2 := filepath.Join(tmp, "agents", "aborted", "wire.jsonl")
	meta2 := model.SessionMeta{Agent: "kimi", SessionID: "kimi-aborted", Cwd: "C:/work/kimi-v2", FilePath: wire2, Sources: []string{wire2}}
	writeJSONL(t, wire2, []map[string]any{
		{"type": "profile.bind", "agentId": "main", "modelAlias": "kimi-v2-profile"},
		{"type": "context.append_message", "agentId": "main", "time": 1700000000000, "message": map[string]any{"role": "user", "content": "TURN1_USER"}},
		ev("turn-1", "step.begin", map[string]any{"step": 1, "startedAt": "2026-10-22T03:00:01Z"}),
		ev("turn-1", "content.part", map[string]any{"step": 1, "part": map[string]any{"type": "text", "text": "ABORTED_STEP_TEXT"}}),
	})
	out1, st2 := scanCollect(t, kp, wire2, &meta2, nil)
	if len(out1) != 1 || out1[0].Text != "TURN1_USER" || stateInt(st2, "rewind_line") != 3 {
		t.Fatalf("unexpected out1/state: %+v %+v", out1, st2)
	}
	appendJSONL(t, wire2, []map[string]any{
		{"type": "context.append_message", "agentId": "main", "time": 1700000005000, "message": map[string]any{"role": "user", "content": "TURN2_USER"}},
		ev("turn-2", "step.begin", map[string]any{"step": "step-a"}),
		ev("turn-2", "content.part", map[string]any{"step": "step-a", "part": map[string]any{"type": "text", "text": "TURN2_DONE"}}),
		ev("turn-2", "tool.call", map[string]any{"step": "step-a", "toolCallId": "c-str", "name": "Bash", "args": map[string]any{"cmd": "ls"}}),
		ev("turn-2", "tool.result", map[string]any{"toolCallId": "c-str", "result": "plain string output"}),
		ev("turn-2", "step.end", map[string]any{"step": "step-a"}),
	})
	out2, st2 := scanCollect(t, kp, wire2, &meta2, st2)
	if len(out2) != 3 ||
		out2[0].Text != "ABORTED_STEP_TEXT" || out2[0].Model != "kimi-v2-profile" ||
		out2[1].Text != "TURN2_USER" ||
		out2[2].Text != "TURN2_DONE" || out2[2].Model != "kimi-v2-profile" || out2[2].Tools[0].Output != "plain string output" {
		t.Fatalf("unexpected out2: %+v", out2)
	}
	if _, hasRewind := st2["rewind_line"]; hasRewind {
		t.Fatalf("expected rewind cleared, got %v", st2)
	}
}

func TestKimiStateTitleBOMAndUsageRecordModel(t *testing.T) {
	tmp := t.TempDir()
	sessDir := filepath.Join(tmp, "sessions", "wm_test", "session_kimi_title")
	wire := filepath.Join(sessDir, "agents", "main", "wire.jsonl")
	if err := os.MkdirAll(filepath.Dir(wire), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessDir, "state.json"), mustJSON(t, map[string]any{
		"id": "session_kimi_title", "title": "Kimi 状态标题", "cwd": "C:/work/kimi-proj",
		"createdAt": "2026-10-22T03:00:00Z", "updatedAt": "2026-10-22T03:01:00Z",
		"agents": map[string]any{"main": map[string]any{}},
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	events := []map[string]any{
		{"type": "context.append_message", "agentId": "main", "time": "2026-10-22T03:00:01Z", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hello kimi"}}}},
		{"type": "context.append_loop_event", "agentId": "main", "time": "2026-10-22T03:00:02Z", "event": map[string]any{"type": "step.begin", "turnId": "t1", "step": 1}},
		{"type": "usage.record", "agentId": "main", "model": "kimi-code/k3.1-pro", "time": "2026-10-22T03:00:03Z"},
		{"type": "context.append_loop_event", "agentId": "main", "time": "2026-10-22T03:00:04Z", "event": map[string]any{"type": "content.part", "turnId": "t1", "step": 1, "part": map[string]any{"type": "text", "text": "hi"}}},
		{"type": "context.append_loop_event", "agentId": "main", "time": "2026-10-22T03:00:05Z", "event": map[string]any{"type": "step.end", "turnId": "t1", "step": 1}},
	}
	var buf bytes.Buffer
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	for _, e := range events {
		buf.Write(mustJSON(t, e))
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(wire, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	kp := NewKimiProvider(tmp)
	metas, err := kp.Discover()
	if err != nil || len(metas) != 1 || metas[0].Title != "Kimi 状态标题" {
		t.Fatalf("unexpected metas: %+v %v", metas, err)
	}
	out, _ := scanCollect(t, kp, wire, &metas[0], nil)
	if len(out) != 2 || out[1].Model != "kimi-code/k3.1-pro" {
		t.Fatalf("unexpected out: %+v", out)
	}
	raw, err := kp.ReadRaw(model.NewJSONLLocator(wire, 1))
	if err != nil || raw["type"] != "context.append_message" {
		t.Fatalf("unexpected raw: %v %v", raw, err)
	}
}

func TestDSHParseMultiFrameReadRawAndConcurrentLRU(t *testing.T) {
	fx := buildAllFixtures(t)
	p := BuildProviders(fx.opts)["dsh"]
	metas, err := p.Discover()
	if err != nil || len(metas) != 1 {
		t.Fatalf("dsh discover: %v %v", metas, err)
	}
	meta := metas[0]
	if meta.SessionID != fx.dsh["session_id"] {
		t.Fatalf("sid = %q", meta.SessionID)
	}
	out, _ := scanCollect(t, p, meta.FilePath, &meta, nil)
	if len(out) != 2 || out[0].Role != "user" || out[1].Role != "assistant" {
		t.Fatalf("unexpected dsh out: %+v", out)
	}
	if out[0].Cwd != "/home/user/dsh-proj" || !strings.Contains(out[0].Text, "deploy") ||
		out[1].Reasoning != "先读脚本" || out[1].Model != "deepseek-test-1" ||
		out[1].Tools[0].Name != "bash" || !strings.Contains(out[1].Tools[0].InputSummary, "deploy.sh") ||
		out[1].Locator.Line != 4 {
		t.Fatalf("unexpected dsh records: %+v", out)
	}
	recs, err := CollectMessages(p, meta)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(recs[1].Tools[0].ResultPreview, "deploy") {
		t.Fatalf("missing tool result preview: %+v", recs[1].Tools[0])
	}
	raw, err := p.ReadRaw(out[0].Locator)
	if err != nil || raw["type"] != "user/message" {
		t.Fatalf("unexpected raw: %v %v", raw, err)
	}

	// Out-of-bounds ReadRaw returns ErrNotFound.
	if _, err := p.ReadRaw(model.NewJSONLZstLocator(meta.FilePath, 0)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for line 0, got %v", err)
	}
	if _, err := p.ReadRaw(model.NewJSONLZstLocator(meta.FilePath, 9999)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for line 9999, got %v", err)
	}

	// Concurrent reads exercise the mutex-guarded LRU under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := CollectMessages(p, meta); err != nil {
				t.Errorf("concurrent CollectMessages: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestZCodeAndOpenCodeParseAndSQLiteFingerprint(t *testing.T) {
	fx := buildAllFixtures(t)
	zp := BuildProviders(fx.opts)["zcode"]
	sessions, err := zp.Discover()
	if err != nil || len(sessions) != 2 {
		t.Fatalf("zcode discover: %+v %v", sessions, err)
	}
	var main, sub model.SessionMeta
	for _, s := range sessions {
		if s.Subagent {
			sub = s
		} else {
			main = s
		}
	}
	if main.Cwd != "/home/user/zcode-work" || main.Title != "数据库会话标题" || !sub.Subagent {
		t.Fatalf("unexpected zcode sessions: main=%+v sub=%+v", main, sub)
	}

	out, _ := scanCollect(t, zp, fx.zcode["db"], &main, nil)
	if len(out) != 3 || out[0].Role != "user" || out[1].Role != "assistant" || out[2].Role != "user" {
		t.Fatalf("unexpected zcode scan: %+v", out)
	}
	if !strings.Contains(out[0].Text, "构建失败") || out[1].Reasoning != "查看 CI 日志" ||
		out[1].Model != "GLM-test-1" || out[1].Tools[0].Name != "Read" ||
		!strings.Contains(out[1].Tools[0].InputSummary, "ci.log") ||
		out[1].Locator.Kind != model.LocatorKindSQLite || out[1].Locator.DB != fx.zcode["db"] ||
		out[0].SessionID != main.SessionID || out[2].SessionID != sub.SessionID || !out[2].Subagent {
		t.Fatalf("unexpected zcode records: %+v", out)
	}

	raw, err := zp.ReadRaw(out[0].Locator)
	if err != nil {
		t.Fatal(err)
	}
	if raw["message"].(map[string]any)["session_id"] != main.SessionID {
		t.Fatalf("unexpected raw message: %v", raw["message"])
	}
	if parts, ok := raw["parts"].([]map[string]any); !ok || len(parts) == 0 {
		t.Fatalf("expected non-empty raw parts, got %#v", raw["parts"])
	}

	// Verify -wal/-shm folding in SourceFingerprint.
	s1, _, err := zp.SourceFingerprint(fx.zcode["db"])
	if err != nil {
		t.Fatal(err)
	}
	walPath := fx.zcode["db"] + "-wal"
	if err := os.WriteFile(walPath, []byte("1234567890"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(walPath)
	s2, _, err := zp.SourceFingerprint(fx.zcode["db"])
	if err != nil {
		t.Fatal(err)
	}
	if s2 != s1+10 {
		t.Fatalf("WAL fingerprint size = %d, want %d", s2, s1+10)
	}

	// OpenCode parse.
	op := BuildProviders(fx.opts)["opencode"]
	ocMetas, err := op.Discover()
	if err != nil || len(ocMetas) != 1 {
		t.Fatalf("opencode discover: %+v %v", ocMetas, err)
	}
	ocOut, _ := scanCollect(t, op, fx.opencode["db"], &ocMetas[0], nil)
	if len(ocOut) != 2 || ocOut[1].Tools[0].Name != "Read" {
		t.Fatalf("unexpected opencode out: %+v", ocOut)
	}
}

func TestUnknownAgentReturnsError(t *testing.T) {
	if _, err := GetProvider(Options{}, "nope"); err == nil {
		t.Fatalf("expected error for unknown agent")
	}
}

func TestBaseHelpersAndClaudeIncrementalEdgeCases(t *testing.T) {
	// SummarizeInput priority keys, whitespace collapse, JSON fallback, cap.
	if got := SummarizeInput(map[string]any{"command": "  echo   hello\nworld  ", "path": "/ignored"}); got != "echo hello world" {
		t.Fatalf("SummarizeInput command = %q", got)
	}
	if got := SummarizeInput(map[string]any{"other": "a<b>c"}); got != `{"other":"a<b>c"}` {
		t.Fatalf("SummarizeInput json = %q", got)
	}
	if got := SummarizeInput("  alpha\t\nbeta  ", 5); got != "alpha" {
		t.Fatalf("SummarizeInput cap = %q", got)
	}
	if got := SummarizeInput(nil); got != "" {
		t.Fatalf("SummarizeInput nil = %q", got)
	}

	// ExtractText / FirstText.
	if got := ExtractText("plain"); got != "plain" {
		t.Fatalf("ExtractText string = %q", got)
	}
	if got := FirstText([]any{"a", map[string]any{"text": "b"}, map[string]any{"text": ""}}); got != "a\nb" {
		t.Fatalf("FirstText = %q", got)
	}

	// ParseISOMS variants.
	if ParseISOMS(1730000000000) != 1730000000000 ||
		ParseISOMS("1730000000000") != 1730000000000 ||
		ParseISOMS("2026-10-20T10:00:00Z") != ParseISOMS("2026-10-20T10:00:00+00:00") ||
		ParseISOMS("invalid") != 0 ||
		ParseISOMS(nil) != 0 ||
		ParseISOMS(true) != 0 {
		t.Fatalf("ParseISOMS mismatch")
	}

	// Claude partial trailing line, forkedFrom, and incremental usage dedup via last_usage_key.
	tmp := t.TempDir()
	sid := "cccccccc-1111-4222-8333-000000000001"
	p := filepath.Join(tmp, "projects", "-work-demo", sid+".jsonl")
	writeJSONL(t, p, []map[string]any{
		{"type": "system", "sessionId": sid, "forkedFrom": map[string]any{"sessionId": "parent-fork-1"}},
		{"type": "assistant", "sessionId": sid, "timestamp": "2026-10-20T10:00:01Z", "message": map[string]any{
			"id": "m_split", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "part 1"}},
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
		}},
	})
	// Append a partial line without trailing newline.
	tailLine := string(mustJSON(t, map[string]any{
		"type": "assistant", "sessionId": sid, "timestamp": "2026-10-20T10:00:02Z",
		"message": map[string]any{
			"id": "m_split", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "part 2"}},
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
		},
	}))
	fh, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fh.WriteString(tailLine[:30])
	fh.Close()

	cp := NewClaudeProvider(tmp)
	metas, _ := cp.Discover()
	meta := metas[0]
	out1, st1 := scanCollect(t, cp, p, &meta, nil)
	if len(out1) != 1 || out1[0].Usage == nil || out1[0].Usage.OutputTokens != 20 || meta.ParentSessionID != "parent-fork-1" {
		t.Fatalf("unexpected scan1: out=%+v meta=%+v", out1, meta)
	}

	// Complete the partial line; same message.id across incremental scan must NOT double-count usage.
	fh, _ = os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = fh.WriteString(tailLine[30:] + "\n")
	fh.Close()
	out2, _ := scanCollect(t, cp, p, &meta, st1)
	if len(out2) != 1 || out2[0].Text != "part 2" || out2[0].Usage != nil {
		t.Fatalf("expected deduplicated nil usage on incremental sibling, got %+v", out2)
	}
}
