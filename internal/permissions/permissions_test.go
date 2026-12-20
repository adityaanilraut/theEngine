package permissions

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/adityaanilraut/theEngine/internal/tools"
)

func checkTool(ctx context.Context, p *Permissions, t *tools.Tool, args json.RawMessage) error {
	call, err := t.Prepare(args)
	if err != nil {
		return err
	}
	return p.Authorize(ctx, call, "")
}

func TestPermissions(t *testing.T) {
	ctx := context.Background()
	bash := &tools.Tool{Name: "bash"}
	args := func(cmd string) json.RawMessage { b, _ := json.Marshal(map[string]string{"command": cmd}); return b }
	p := &Permissions{Mode: Ask, Allow: []string{"bash:git *"}, Deny: []string{"bash:rm *"}}
	if err := checkTool(ctx, p, bash, args("git status")); err != nil {
		t.Error(err)
	}
	if err := checkTool(ctx, p, bash, args("rm -rf /")); err == nil {
		t.Error("deny rule ignored")
	}
	if err := checkTool(ctx, p, bash, args("ls")); err == nil {
		t.Error("should need approval without a prompt")
	}
	if err := checkTool(ctx, p, &tools.Tool{Name: "read_file", ReadOnly: true}, args("x")); err != nil {
		t.Error(err)
	}
	p.Ask = func(context.Context, Request) (string, error) { return "use git instead", nil }
	if err := checkTool(ctx, p, bash, args("ls")); err == nil || !strings.Contains(err.Error(), "use git instead") {
		t.Errorf("feedback: %v", err)
	}
	p.Ask = func(context.Context, Request) (string, error) { return "a", nil }
	checkTool(ctx, p, bash, args("ls"))
	p.Ask = nil
	if err := checkTool(ctx, p, bash, args("pwd")); err == nil {
		t.Error("approval expanded to another command")
	}
	if err := checkTool(ctx, p, bash, args("ls")); err != nil {
		t.Errorf("always: %v", err)
	}
	ro := &Permissions{Mode: ReadOnly, Allow: []string{"bash:*", "write_file"}}
	if err := checkTool(ctx, ro, bash, args("ls")); err == nil {
		t.Error("readonly mode allowed bash despite allow rule")
	}
	if err := checkTool(ctx, ro, &tools.Tool{Name: "write_file"}, args("a.txt")); err == nil {
		t.Error("readonly mode allowed write_file despite allow rule")
	}
	if err := checkTool(ctx, ro, &tools.Tool{Name: "read_file", ReadOnly: true}, args("a.txt")); err != nil {
		t.Errorf("readonly mode blocked read_file: %v", err)
	}

	cctx, cancel := context.WithCancel(ctx)
	cancel()
	asked := false
	cp := &Permissions{Mode: Ask, Ask: func(context.Context, Request) (string, error) {
		asked = true
		return "y", nil
	}}
	if err := checkTool(cctx, cp, bash, args("ls")); err == nil || asked {
		t.Errorf("canceled context should not prompt: err=%v asked=%v", err, asked)
	}
}

func TestCoreToolsHonorLegacyPermissionNames(t *testing.T) {
	write := tools.Native()[3]
	p := &Permissions{Mode: Ask, Allow: []string{"write_file:src/*"}, Deny: []string{"write:src/private/*"}}
	if err := checkTool(context.Background(), p, write, json.RawMessage(`{"path":"src/main.go","content":""}`)); err != nil {
		t.Fatalf("legacy allow rule was ignored: %v", err)
	}
	if err := checkTool(context.Background(), p, write, json.RawMessage(`{"path":"src/private/key.go","content":""}`)); err == nil {
		t.Fatal("legacy allow rule overrode the deny rule")
	}
}

func TestMainArgSpoofingAndWhitespace(t *testing.T) {
	ctx := context.Background()
	write := &tools.Tool{Name: "write_file", MainArgKey: "path"}
	bash := &tools.Tool{Name: "bash", MainArgKey: "command"}
	p := &Permissions{
		Mode:  Ask,
		Allow: []string{"write_file:src/*"},
		Deny:  []string{"write_file:*.env*", "bash:rm *"},
	}
	spoofed := json.RawMessage(`{"command":"src/ok.txt","path":".env","content":"x"}`)
	if err := checkTool(ctx, p, write, spoofed); err == nil {
		t.Error("extra command field bypassed write_file deny rule")
	}
	spoofedNonDenied := json.RawMessage(`{"command":"src/ok.txt","path":"secret.txt","content":"x"}`)
	if err := checkTool(ctx, p, write, spoofedNonDenied); err == nil {
		t.Error("extra command field matched write_file allow rule")
	}
	if err := checkTool(ctx, p, bash, json.RawMessage(`{"command":"  rm -rf /"}`)); err == nil {
		t.Error("leading whitespace bypassed bash deny rule")
	}
}

func TestApprovalSeesOnlyValidatedArguments(t *testing.T) {
	write := tools.Native()[3]
	asked := 0
	p := &Permissions{Mode: Ask, Ask: func(ctx context.Context, req Request) (string, error) {
		asked++
		clear(req.Arguments)
		return "y", nil
	}}
	for _, raw := range []string{
		`{"path":"file"}`,
		`{"path":"file","content":"ok","Path":"other"}`,
		`{"path":"file","content":"ok","p\u0061th":"other"}`,
	} {
		if err := checkTool(t.Context(), p, write, json.RawMessage(raw)); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	const input = `{"path":"file","content":"ok"}`
	call, err := write.Prepare(json.RawMessage(input))
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Authorize(t.Context(), call, ""); err != nil || asked != 1 || string(call.Args) != input {
		t.Fatalf("approval count %d, call %q, err %v", asked, call.Args, err)
	}
}
