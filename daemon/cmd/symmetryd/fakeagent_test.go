package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const fakeAgentMarker = "fake-agent"

// agent is a scripted child process. Each step is "verb" or "verb argument":
//
//	out <line>       print one stdout line ($SEED is the canonical seed file, JSON-quoted)
//	err <line>       print one stderr line
//	env              print the whole environment, one variable per line
//	write <path> <content>
//	dump <src> <dst> copy the file at src (env expanded) to dst
//	ack-seed         read the seed frame from stdin and acknowledge it
//	eof              read stdin until EOF
//	hang             block until killed
//	exit <code>
type agent []string

// argv runs the script as an untrusted binary: the daemon passes it through and
// delivers the seed over stdin.
func (script agent) argv(t testing.TB) []string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{self, fakeAgentMarker, script.encode()}
}

// codex and claude run the script as the trusted PATH binary.
func (script agent) codex() []string  { return []string{"codex", "exec", "--model", script.encode()} }
func (script agent) claude() []string { return []string{"claude", "--model", script.encode()} }

func (script agent) encode() string {
	raw, err := json.Marshal([]string(script))
	if err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

func runFakeAgentIfChild() {
	if strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe") == "ccc" {
		playCCC(os.Args[1:])
		os.Exit(0)
	}
	encoded := ""
	switch {
	case len(os.Args) == 3 && os.Args[1] == fakeAgentMarker:
		encoded = os.Args[2]
	case isFakeCLI(os.Args[0]):
		for index := 1; index+1 < len(os.Args); index++ {
			if os.Args[index] == "--model" {
				encoded = os.Args[index+1]
			}
		}
		if encoded == "" {
			os.Exit(1) // capability probes find an unusable CLI
		}
	default:
		return
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	var script []string
	if err == nil {
		err = json.Unmarshal(raw, &script)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake agent:", err)
		os.Exit(125)
	}
	play(script)
	os.Exit(0)
}

// fakeCCCSession is the session id every fake `ccc` conversion reports. It is
// the thread id a codexTurn announces.
const fakeCCCSession = "thread-1"

// playCCC converts `continue ... --target-home DIR` by staging one file there.
func playCCC(args []string) {
	for index := 1; index+1 < len(args); index++ {
		if args[index] == "--target-home" {
			_ = os.MkdirAll(args[index+1], 0o700)
			if err := os.WriteFile(filepath.Join(args[index+1], "session.txt"), []byte("converted session"), 0o600); err != nil {
				os.Exit(1)
			}
		}
	}
	fmt.Printf(`{"converted":true,"installed":true,"loaded":true,"seeded_target_session_id":%q}`, fakeCCCSession)
}

func isFakeCLI(argv0 string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(argv0)), ".exe")
	return name == "codex" || name == "claude" || name == "omp"
}

func play(script []string) {
	stdin := bufio.NewReader(os.Stdin)
	for _, step := range script {
		verb, argument, _ := strings.Cut(step, " ")
		switch verb {
		case "out":
			if strings.Contains(argument, "$SEED") {
				seed, _ := os.ReadFile(os.Getenv("SYMMETRY_SEED_FILE"))
				quoted, _ := json.Marshal(string(seed))
				argument = strings.ReplaceAll(argument, "$SEED", string(quoted))
			}
			fmt.Println(argument)
		case "err":
			fmt.Fprintln(os.Stderr, argument)
		case "env":
			fmt.Println(strings.Join(os.Environ(), "\n"))
		case "write":
			path, content, _ := strings.Cut(argument, " ")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		case "dump":
			source, target, _ := strings.Cut(argument, " ")
			content, err := os.ReadFile(os.ExpandEnv(source))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			if err := os.WriteFile(target, content, 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		case "ack-seed":
			line, _ := stdin.ReadBytes('\n')
			var frame struct {
				RunID  string `json:"run_id"`
				TurnID string `json:"turn_id"`
				SHA    string `json:"seed_sha256"`
			}
			_ = json.Unmarshal(line, &frame)
			fmt.Printf(`{"symmetry_event":"seed_ack","run_id":%q,"turn_id":%q,"seed_sha256":%q}`+"\n", frame.RunID, frame.TurnID, frame.SHA)
		case "eof":
			_, _ = io.Copy(io.Discard, stdin)
		case "hang":
			time.Sleep(2 * time.Minute)
		case "exit":
			code, _ := strconv.Atoi(argument)
			os.Exit(code)
		}
	}
}

// Native stream frames of a complete, successful Codex turn around the given
// item frames.
func codexTurn(items ...string) agent {
	script := agent{
		`out {"type":"thread.started","thread_id":"thread-1"}`,
		`out {"type":"turn.started"}`,
	}
	for _, item := range items {
		script = append(script, "out "+item)
	}
	return append(script, `out {"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}`)
}

func codexReply(text string) string {
	quoted, _ := json.Marshal(text)
	return `{"type":"item.completed","item":{"type":"agent_message","text":` + string(quoted) + `}}`
}
