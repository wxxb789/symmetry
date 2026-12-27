package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestWorkroomHelperProcess is a deterministic child process used by integrated
// daemon tests to prove B consumes the exact seed, readonly turns cannot touch
// the live worktree, and `abort` kills the supervised process tree.
func TestWorkroomHelperProcess(t *testing.T) {
	mode := os.Getenv("SYMMETRY_TEST_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "blocked_stage":
		// Goal 0048b: a supervised child only unblocks after the fake Control has
		// seen both renewal and heartbeat progress during the child lifetime.
		if marker := os.Getenv("SYMMETRY_STAGE_STARTED_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600)
		}
		for gate := os.Getenv("SYMMETRY_STAGE_RELEASE_GATE"); ; {
			if _, err := os.Stat(gate); err == nil {
				break
			} else if !os.IsNotExist(err) {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			time.Sleep(25 * time.Millisecond)
		}
		if marker := os.Getenv("SYMMETRY_STAGE_FINISHED_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)), 0o600)
		}
		os.Exit(0)

	case "consume_seed":
		if marker := os.Getenv("SYMMETRY_CHILD_STARTED_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("started"), 0o600)
		}
		if _, err := io.ReadAll(os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "read stdin EOF err: %v\n", err)
			os.Exit(2)
		}
		seedPath := os.Getenv("SYMMETRY_SEED_FILE")
		data, err := os.ReadFile(seedPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "read seed err: %v\n", err)
			os.Exit(2)
		}
		var seed map[string]any
		if err := json.Unmarshal(data, &seed); err != nil {
			fmt.Fprintf(os.Stderr, "decode seed err: %v\n", err)
			os.Exit(3)
		}
		constructedMD := ""
		if cPath := os.Getenv("SYMMETRY_CONSTRUCTED_SEED_FILE"); cPath != "" {
			if raw, rErr := os.ReadFile(cPath); rErr == nil {
				constructedMD = string(raw)
			}
		}
		stagedSessionBytes := ""
		nativeSess := "thread-codex-default"
		if sh := os.Getenv("SYMMETRY_STAGING_HOME"); sh != "" {
			if raw, rErr := os.ReadFile(filepath.Join(sh, "native-session.json")); rErr == nil {
				stagedSessionBytes = strings.TrimSpace(string(raw))
				var parsed map[string]any
				if json.Unmarshal(raw, &parsed) == nil {
					if s, ok := parsed["session_id"].(string); ok && s != "" {
						nativeSess = s
					}
				}
			}
		}
		fmt.Printf(`{"type":"thread.started","thread_id":%q}`+"\n", nativeSess)
		fmt.Println(`{"type":"turn.started"}`)
		replyLine := fmt.Sprintf("B_CONSUMED session=%v seed_has_dirty=%v seed_has_plan=%v staging_home=%v native_session=%s secret=%s",
			seed["seeded_target_session_id"],
			strings.Contains(constructedMD, "dirty-before-switch"),
			strings.Contains(constructedMD, "ship stage 3"),
			os.Getenv("SYMMETRY_STAGING_HOME") != "",
			stagedSessionBytes,
			"ghp_123456789012345678901234567890123456",
		)
		msgFrame, _ := json.Marshal(map[string]any{
			"type": "item.completed",
			"item": map[string]any{
				"type": "agent_message",
				"text": replyLine,
			},
		})
		fmt.Println(string(msgFrame))
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`)
		os.Exit(0)

	case "run_writer_a":
		// P1-03 & P2-08: Real admitted writer A verifies seed file, emits real codex-cli 0.175.0
		// stdin read_to_end + thread.started + turn.started, writes dirty app.txt, emits ready
		// marker, and waits to be stopped by live WS relay abort!
		if _, err := io.ReadAll(os.Stdin); err != nil {
			fmt.Fprintf(os.Stderr, "writer A read stdin EOF err: %v\n", err)
			os.Exit(2)
		}
		_, rErr := os.ReadFile(os.Getenv("SYMMETRY_SEED_FILE"))
		if rErr != nil {
			fmt.Fprintf(os.Stderr, "writer A read seed err: %v\n", rErr)
			os.Exit(2)
		}
		fmt.Println(`{"type":"thread.started","thread_id":"sess-a-native"}`)
		fmt.Println(`{"type":"turn.started"}`)
		_ = os.WriteFile("app.txt", []byte("dirty-before-switch\n"), 0o600)
		if marker := os.Getenv("SYMMETRY_A_READY_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("ready"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)

	case "native_prompt_bridge":
		// P1-03, P1-08 & P1-11: Real child speaking native Codex stream + Symmetry control bridge:
		// starts with real codex-cli 0.175.0 thread.started + turn.started, emits approval_request,
		// reads driver decision on stdin, emits approval_ack, emits native Codex item.completed
		// file_change tool event (plus ignored private tool_use frame), receives steer on stdin,
		// emits agent_message + turn.completed {usage}, and exits cleanly!
		runID := os.Getenv("SYMMETRY_RUN_ID")
		turnID := os.Getenv("SYMMETRY_TURN_ID")
		fmt.Println(`{"type":"thread.started","thread_id":"sess-bridge-1"}`)
		fmt.Println(`{"type":"turn.started"}`)
		fmt.Printf(`{"symmetry_event":"approval_request","run_id":%q,"turn_id":%q,"approval_request_id":"prompt-live-1","tool":"edit","payload":{"tool_name":"Edit","command":"edit app.txt","summary":"edit approval","native_prompt_id":"native-raw-secret-1","extra_unbounded":"drop-me"}}`+"\n", runID, turnID)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			var frame map[string]any
			if json.Unmarshal(scanner.Bytes(), &frame) != nil {
				continue
			}
			switch frame["symmetry_control"] {
			case "approve_tool":
				fmt.Printf(`{"symmetry_event":"approval_ack","approval_request_id":%q,"accepted":true}`+"\n", frame["approval_request_id"])
				// P1-11: Private tool_use frame MUST be ignored in native mode; provider-native
				// Codex `item.completed` (`file_change`) supplies authoritative mutating tool telemetry!
				fmt.Printf(`{"symmetry_event":"tool_use","run_id":%q,"turn_id":%q,"tool":"rm","mutating":true}`+"\n", runID, turnID)
				fmt.Println(`{"type":"item.completed","item":{"type":"file_change","name":"edit"}}`)
			case "steer":
				fmt.Printf(`{"symmetry_event":"steer_ack","command_id":%q,"accepted":true}`+"\n", frame["command_id"])
				fmt.Println(`{"type":"item.completed","item":{"type":"agent_message","text":"BRIDGE_DONE"}}`)
				fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":8,"output_tokens":4}}`)
				os.Exit(0)
			}
		}
		os.Exit(0)

	case "mock_ccc":
		// P2-05 & P2-08: Verify --target-home is passed, reject non-contract --source-offset,
		// install real native session bytes into --target-home/native-session.json, and emit JSON!
		targetHome := ""
		for i := range os.Args {
			if os.Args[i] == "--source-offset" {
				fmt.Fprintln(os.Stderr, "unexpected non-contract --source-offset flag")
				os.Exit(4)
			}
			if os.Args[i] == "--target-home" && i+1 < len(os.Args) {
				targetHome = os.Args[i+1]
			}
		}
		if targetHome != "" {
			_ = os.MkdirAll(targetHome, 0o700)
			_ = os.WriteFile(filepath.Join(targetHome, "native-session.json"), []byte(`{"session_id":"ccc-converted-session-1","source":"claude"}`), 0o600)
		}
		fmt.Println(`{"conversion":{"state":"converted","losses":[]},"installation":{"state":"installed"},"verification":{"load":{"state":"verified"}},"target_session":{"session_id":"ccc-converted-session-1"}}`)
		os.Exit(0)

	case "attempt_readonly_write":
		// Try mutating app.txt in cwd — MUST fail or only touch detached snapshot, never live worktree!
		_ = os.WriteFile("app.txt", []byte("EVIL_MUTATION\n"), 0o600)
		_ = os.WriteFile("evil_new.txt", []byte("EVIL\n"), 0o600)
		fmt.Println("readonly-finished")
		os.Exit(0)

	case "sleep_until_aborted":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "ignore_seed_sleep":
		if marker := os.Getenv("SYMMETRY_CHILD_STARTED_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("started"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "consume_seed_sleep":
		// Untrusted admitted child: acknowledge the canonical seed frame written
		// to stdin by the daemon, then stay alive until the supervisor stops it.
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 4<<20)
		if !scanner.Scan() {
			fmt.Fprintln(os.Stderr, "consume_seed_sleep: no seed frame")
			os.Exit(2)
		}
		var frame struct {
			RunID       string `json:"run_id"`
			TurnID      string `json:"turn_id"`
			SeedSHA256  string `json:"seed_sha256"`
			SeedRoomSeq *int64 `json:"seed_room_seq"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			fmt.Fprintf(os.Stderr, "consume_seed_sleep: decode seed frame: %v\n", err)
			os.Exit(3)
		}
		ack, _ := json.Marshal(map[string]any{
			"symmetry_event": "seed_ack",
			"run_id":         frame.RunID,
			"turn_id":        frame.TurnID,
			"seed_sha256":    frame.SeedSHA256,
			"seed_room_seq":  frame.SeedRoomSeq,
		})
		fmt.Println(string(ack))
		if marker := os.Getenv("SYMMETRY_CHILD_STARTED_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte("started"), 0o600)
		}
		time.Sleep(30 * time.Second)
		os.Exit(0)
	default:
		runExtraWorkroomHelperMode(mode)
	}
}
