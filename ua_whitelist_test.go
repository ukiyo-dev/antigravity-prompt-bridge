package main

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/MoeForge/moego/json"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	internalpluginhost "github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginstore"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"gopkg.in/yaml.v3"
)

func TestDecodeConfigUAWhitelistFormatsAndValidation(t *testing.T) {
	cfg, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_targets: "antigravity-a@gmail.com.json, codex-*.json, oauth:antigravity"
ua_whitelist_patterns: "claude-cli/*, re:^opencode/[0-9]{1,3}\\.[0-9]+$, antigravity/*"
ua_on_mismatch: reject
`))
	if err != nil {
		t.Fatalf("DecodeConfig scalar failed: %v", err)
	}
	if !cfg.UAWhitelistEnabled || cfg.UAOnMismatch != UAOnMismatchReject {
		t.Fatalf("unexpected flags: enabled=%v onMismatch=%q", cfg.UAWhitelistEnabled, cfg.UAOnMismatch)
	}
	if len(cfg.UAWhitelistTargets) != 3 {
		t.Fatalf("targets len = %d, want 3: %#v", len(cfg.UAWhitelistTargets), cfg.UAWhitelistTargets)
	}
	if len(cfg.UAWhitelistPatterns) != 3 {
		t.Fatalf("patterns len = %d, want 3 (must keep comma inside {1,3}): %#v", len(cfg.UAWhitelistPatterns), cfg.UAWhitelistPatterns)
	}

	// Multiline scalar + YAML array forms.
	cfgMulti, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_targets:
  - "antigravity-vip-*.json"
  - "index:bd506b67a2700e49"
ua_whitelist_patterns: |
  opencode/*
  re:^my-client/\d{1,2}\.\d+$
ua_on_mismatch: fallback
`))
	if err != nil {
		t.Fatalf("DecodeConfig multiline/sequence failed: %v", err)
	}
	if cfgMulti.UAOnMismatch != UAOnMismatchFallback || len(cfgMulti.UAWhitelistTargets) != 2 || len(cfgMulti.UAWhitelistPatterns) != 2 {
		t.Fatalf("unexpected multiline config: %+v", cfgMulti)
	}

	// Invalid regex must fail config decode immediately.
	if _, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_patterns: "re:[unclosed"
`)); err == nil {
		t.Fatal("expected error for invalid regex pattern")
	}

	// Invalid ua_on_mismatch must fail config decode.
	if _, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_on_mismatch: drop
`)); err == nil {
		t.Fatal("expected error for invalid ua_on_mismatch")
	}
}

func TestDecodeConfigUASubstitution(t *testing.T) {
	// Defaults: substitution off, built-in value.
	cfg, err := DecodeConfig(nil)
	if err != nil {
		t.Fatalf("DecodeConfig default: %v", err)
	}
	if cfg.UASubstituteEnabled {
		t.Fatalf("default substitution must be off")
	}
	if cfg.UASubstituteValue != DefaultUASubstituteValue {
		t.Fatalf("default ua_substitute_value = %q, want %q", cfg.UASubstituteValue, DefaultUASubstituteValue)
	}
	if got := cfg.effectiveUASubstituteValue(); got != "" {
		t.Fatalf("disabled substitution must produce empty effective value, got %q", got)
	}

	// Explicit value is used verbatim.
	cfgOn, err := DecodeConfig([]byte(`
ua_substitute_enabled: true
ua_substitute_value: "custom/9.9 (test)"
`))
	if err != nil {
		t.Fatalf("DecodeConfig substitution on: %v", err)
	}
	if got, want := cfgOn.effectiveUASubstituteValue(), "custom/9.9 (test)"; got != want {
		t.Fatalf("effective value = %q, want %q", got, want)
	}

	// Blank value restores the built-in default.
	cfgBlank, err := DecodeConfig([]byte(`
ua_substitute_enabled: true
ua_substitute_value: "   "
`))
	if err != nil {
		t.Fatalf("DecodeConfig blank substitution value: %v", err)
	}
	if got, want := cfgBlank.effectiveUASubstituteValue(), DefaultUASubstituteValue; got != want {
		t.Fatalf("effective value with default = %q, want %q", got, want)
	}

	// CR/LF/NUL in the value must be rejected at decode time.
	for _, bad := range []string{
		"ua_substitute_enabled: true\nua_substitute_value: \"bad\\nvalue\"\n",
		"ua_substitute_enabled: true\nua_substitute_value: \"bad\\rvalue\"\n",
		"ua_substitute_enabled: true\nua_substitute_value: \"bad\\x00value\"\n",
	} {
		if _, derr := DecodeConfig([]byte(bad)); derr == nil {
			t.Fatalf("expected decode error for control characters in ua_substitute_value: %q", bad)
		}
	}
}

func TestInterceptAfterAuthUASubstitution(t *testing.T) {
	mkReq := func(toFormat, ua string) pluginapi.RequestInterceptRequest {
		headers := http.Header{}
		if ua != "" {
			headers.Set("User-Agent", ua)
		}
		return pluginapi.RequestInterceptRequest{
			ToFormat: toFormat,
			Headers:  headers,
		}
	}

	// 1. Enabled + antigravity + no whitelist -> substitute default UA.
	cfgSub, err := DecodeConfig([]byte("ua_substitute_enabled: true\n"))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}
	resp := InterceptAfterAuth(mkReq("antigravity", "curl/8.7.1"), cfgSub)
	if resp.Terminate || len(resp.Headers) != 1 || resp.Headers.Get("User-Agent") != DefaultUASubstituteValue {
		t.Fatalf("expected default substitution, got %+v", resp)
	}

	// 3. Non-antigravity targets are never substituted.
	for _, format := range []string{"codex", "openai", "claude", ""} {
		resp = InterceptAfterAuth(mkReq(format, "curl/8.7.1"), cfgSub)
		if resp.Terminate || len(resp.Headers) != 0 {
			t.Fatalf("format %q must not be substituted, got %+v", format, resp)
		}
	}

	// 4. Disabled (default) -> pass-through even for antigravity.
	cfgOff := DefaultConfig()
	resp = InterceptAfterAuth(mkReq("antigravity", "curl/8.7.1"), cfgOff)
	if resp.Terminate || len(resp.Headers) != 0 {
		t.Fatalf("disabled substitution must pass through, got %+v", resp)
	}

	// 5. Case-insensitive antigravity match.
	resp = InterceptAfterAuth(mkReq("Antigravity", "curl/8.7.1"), cfgSub)
	if resp.Headers.Get("User-Agent") != DefaultUASubstituteValue {
		t.Fatalf("expected case-insensitive antigravity substitution, got %+v", resp)
	}

	// 6. Whitelist runs first: a rejected inbound UA terminates with 403 and
	//    must NOT carry the substituted header.
	cfgBoth, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_patterns: "opencode/*"
ua_substitute_enabled: true
`))
	if err != nil {
		t.Fatalf("DecodeConfig both: %v", err)
	}
	denied := InterceptAfterAuth(mkReq("antigravity", "curl/8.7.1"), cfgBoth)
	if !denied.Terminate || denied.StatusCode != http.StatusForbidden || len(denied.Headers) != 0 {
		t.Fatalf("whitelist reject must win over substitution, got %+v", denied)
	}

	// 7. Whitelist pass -> substitution applies on top.
	allowed := InterceptAfterAuth(mkReq("antigravity", "opencode/1.4.2"), cfgBoth)
	if allowed.Terminate || allowed.Headers.Get("User-Agent") != DefaultUASubstituteValue {
		t.Fatalf("expected substitution after whitelist pass, got %+v", allowed)
	}

	// 8. Missing inbound UA with substitution only (no whitelist) -> substitute.
	resp = InterceptAfterAuth(mkReq("antigravity", ""), cfgSub)
	if resp.Terminate || resp.Headers.Get("User-Agent") != DefaultUASubstituteValue {
		t.Fatalf("expected substitution for missing inbound UA, got %+v", resp)
	}
}

func TestInterceptAfterAuthTargetsPatternsAndFailClosed(t *testing.T) {
	cfg, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_targets:
  - "antigravity-vip-*.json"
  - "oauth:codex"
  - "deadbeef01"
ua_whitelist_patterns:
  - "claude-cli/*"
  - "opencode/?"
  - "re:^CodexCLI/[0-9]{1,2}\\.[0-9]+$"
ua_on_mismatch: reject
`))
	if err != nil {
		t.Fatalf("DecodeConfig: %v", err)
	}

	mkReq := func(authID, authIndex, toFormat string, uas ...string) pluginapi.RequestInterceptRequest {
		headers := http.Header{}
		for _, ua := range uas {
			headers.Add("User-Agent", ua)
		}
		return pluginapi.RequestInterceptRequest{
			ToFormat: toFormat,
			Headers:  headers,
			Metadata: map[string]any{
				coreexecutor.SelectedAuthMetadataKey:      authID,
				coreexecutor.SelectedAuthIndexMetadataKey: authIndex,
			},
		}
	}

	// 1. Protected OAuth credential + matching glob UA (case-insensitive) -> allow.
	if resp := InterceptAfterAuth(mkReq("antigravity-vip-1@gmail.com.json", "idx1", "antigravity", "Claude-CLI/2.1.321 (external, cli)"), cfg); resp.Terminate {
		t.Fatalf("expected allowed UA to pass, got %+v", resp)
	}

	// 2. Protected OAuth credential + matching ? wildcard -> allow.
	if resp := InterceptAfterAuth(mkReq("codex-alice@gmail.com.json", "idx2", "codex", "opencode/9"), cfg); resp.Terminate {
		t.Fatalf("expected ? wildcard UA to pass, got %+v", resp)
	}

	// 3. Protected by auth_index + matching regex UA -> allow.
	if resp := InterceptAfterAuth(mkReq("xai-normal.json", "deadbeef01", "xai", "CodexCLI/12.4"), cfg); resp.Terminate {
		t.Fatalf("expected regex UA to pass, got %+v", resp)
	}

	// 4. Protected OAuth credential + disallowed UA -> immediate 403 request terminate.
	resp := InterceptAfterAuth(mkReq("antigravity-vip-1@gmail.com.json", "idx1", "antigravity", "curl/8.7.1"), cfg)
	if !resp.Terminate || resp.TerminateScope != "request" || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 request terminate, got %+v", resp)
	}
	if !strings.Contains(string(resp.ResponseBody), uaRejectCode) {
		t.Fatalf("unexpected 403 body: %s", string(resp.ResponseBody))
	}
	if strings.Contains(string(resp.ResponseBody), "antigravity-vip-1") {
		t.Fatalf("403 response must not leak credential id: %s", string(resp.ResponseBody))
	}

	// 5. Missing User-Agent header -> fail-closed 403.
	if resp := InterceptAfterAuth(mkReq("codex-alice@gmail.com.json", "idx2", "codex"), cfg); !resp.Terminate || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for missing User-Agent, got %+v", resp)
	}

	// 6. Multi-header smuggling (one allowed + one disallowed) -> fail-closed 403.
	if resp := InterceptAfterAuth(mkReq("codex-alice@gmail.com.json", "idx2", "codex", "claude-cli/2.1", "evil-scraper/1.0"), cfg); !resp.Terminate || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for mixed User-Agent headers, got %+v", resp)
	}

	// 7. oauth:codex must NOT match a config API-key credential (non-.json ID).
	if resp := InterceptAfterAuth(mkReq("codex:apikey-1", "idx3", "codex", "curl/8.7.1"), cfg); resp.Terminate {
		t.Fatalf("oauth:codex should not match non-OAuth credential ID, got %+v", resp)
	}

	// 8. Unprotected credential passes even with arbitrary UA.
	if resp := InterceptAfterAuth(mkReq("antigravity-regular@gmail.com.json", "idx4", "antigravity", "curl/8.7.1"), cfg); resp.Terminate {
		t.Fatalf("unprotected credential should pass, got %+v", resp)
	}

	// 9. Enabled with empty allow list -> fail-closed 403 on matching target.
	emptyAllowCfg, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_whitelist_targets: "antigravity-vip-*.json"
`))
	if err != nil {
		t.Fatalf("DecodeConfig empty allow: %v", err)
	}
	if resp := InterceptAfterAuth(mkReq("antigravity-vip-1@gmail.com.json", "idx1", "antigravity", "claude-cli/2.1"), emptyAllowCfg); !resp.Terminate || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected fail-closed 403 when allow list is empty, got %+v", resp)
	}

	// 10. Disabled -> passes everything.
	disabledCfg := DefaultConfig()
	if resp := InterceptAfterAuth(mkReq("antigravity-vip-1@gmail.com.json", "idx1", "antigravity", "curl/8.7.1"), disabledCfg); resp.Terminate {
		t.Fatalf("disabled whitelist should never terminate, got %+v", resp)
	}
}

func TestInterceptAfterAuthMultiBatchRulesPrecedence(t *testing.T) {
	cfg, err := DecodeConfig([]byte(`
ua_whitelist_enabled: true
ua_rules:
  - targets: ["antigravity-special@gmail.com.json"]
    allow: ["my-private-client/*"]
    on_mismatch: reject
  - targets: ["oauth:antigravity"]
    allow: ["opencode/*"]
    on_mismatch: fallback
`))
	if err != nil {
		t.Fatalf("DecodeConfig multi-rules: %v", err)
	}

	specialReq := pluginapi.RequestInterceptRequest{
		ToFormat: "antigravity",
		Headers:  http.Header{"User-Agent": {"opencode/1.0"}},
		Metadata: map[string]any{coreexecutor.SelectedAuthMetadataKey: "antigravity-special@gmail.com.json"},
	}
	// First rule matches special account and rejects opencode/* with scope=request.
	resp := InterceptAfterAuth(specialReq, cfg)
	if !resp.Terminate || resp.TerminateScope != "request" || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected first rule reject, got %+v", resp)
	}

	// Other antigravity OAuth account hits second rule (fallback scope=credential).
	generalReq := pluginapi.RequestInterceptRequest{
		ToFormat: "antigravity",
		Headers:  http.Header{"User-Agent": {"curl/8.0"}},
		Metadata: map[string]any{coreexecutor.SelectedAuthMetadataKey: "antigravity-other@gmail.com.json"},
	}
	resp2 := InterceptAfterAuth(generalReq, cfg)
	if !resp2.Terminate || resp2.TerminateScope != "credential" || resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected second rule fallback credential terminate, got %+v", resp2)
	}
}

type uaTestExecutor struct {
	id    string
	mu    sync.Mutex
	calls []string
}

func (e *uaTestExecutor) Identifier() string { return e.id }
func (e *uaTestExecutor) Execute(_ context.Context, auth *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if auth != nil {
		e.calls = append(e.calls, auth.ID)
	}
	return coreexecutor.Response{Payload: []byte("ok:" + auth.ID)}, nil
}
func (e *uaTestExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, nil
}
func (e *uaTestExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (e *uaTestExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, nil
}
func (e *uaTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}
func (e *uaTestExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}
func (e *uaTestExecutor) Reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = nil
}

func TestLiveDynamicLibraryUAWhitelistInCPAHostAndAuthManager(t *testing.T) {
	pluginDir, err := os.MkdirTemp("", "agy-bridge-ua-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(pluginDir) })
	ext := internalpluginhost.PluginExtension(runtime.GOOS)
	libPath := filepath.Join(pluginDir, PluginName+ext)

	if archivePath := os.Getenv("BRIDGE_TEST_ARCHIVE"); archivePath != "" {
		archive, errRead := os.ReadFile(archivePath)
		if errRead != nil {
			t.Fatalf("read store archive: %v", errRead)
		}
		if _, errInstall := pluginstore.InstallArchive(archive, pluginstore.Plugin{
			ID: PluginName, Version: os.Getenv("VERSION"),
		}, pluginstore.InstallOptions{PluginsDir: pluginDir}); errInstall != nil {
			t.Fatalf("CPA store install: %v", errInstall)
		}
	} else {
		buildCmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", libPath, ".")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=1")
		if out, errBuild := buildCmd.CombinedOutput(); errBuild != nil {
			t.Fatalf("go build c-shared failed: %v\n%s", errBuild, string(out))
		}
	}

	applyPluginYAML := func(host *internalpluginhost.Host, rawYAML string) {
		t.Helper()
		var rawNode yaml.Node
		if errYaml := yaml.Unmarshal([]byte(rawYAML), &rawNode); errYaml != nil {
			t.Fatalf("unmarshal plugin config yaml: %v", errYaml)
		}
		enabled := true
		cfg := &internalconfig.Config{
			Plugins: internalconfig.PluginsConfig{
				Enabled: true,
				Dir:     pluginDir,
				Configs: map[string]internalconfig.PluginInstanceConfig{
					PluginName: {
						Enabled:  &enabled,
						Priority: 100,
						Raw:      *rawNode.Content[0],
					},
				},
			},
		}
		cfg.NormalizePluginsConfig()
		host.ApplyConfig(context.Background(), cfg)
	}

	host := internalpluginhost.New()
	t.Cleanup(func() { host.ShutdownAllContext(context.Background()) })

	applyPluginYAML(host, `
enabled: true
priority: 100
ua_whitelist_enabled: true
ua_whitelist_targets: "antigravity-locked-*.json"
ua_whitelist_patterns: "opencode/*, claude-cli/*"
ua_on_mismatch: reject
`)

	const provider = "antigravity"
	const model = "ua-test-gemini-model"
	const lockedID = "antigravity-locked-1.json"
	const openID = "antigravity-open-1.json"

	executor := &uaTestExecutor{id: provider}
	manager := coreauth.NewManager(nil, &coreauth.FillFirstSelector{}, nil)
	manager.SetConfig(&internalconfig.Config{})
	manager.SetRetryConfig(2, 0, 5)
	manager.RegisterExecutor(executor)

	for _, item := range []struct {
		id       string
		priority string
	}{
		{id: lockedID, priority: "10"},
		{id: openID, priority: "1"},
	} {
		registry.GetGlobalRegistry().RegisterClient(item.id, provider, []*registry.ModelInfo{{ID: model}})
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(item.id) })
		if _, errReg := manager.Register(context.Background(), &coreauth.Auth{
			ID:         item.id,
			FileName:   item.id,
			Provider:   provider,
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{"priority": item.priority},
		}); errReg != nil {
			t.Fatalf("Register(%s): %v", item.id, errReg)
		}
	}

	afterAuthBridge := func(ctx context.Context, req coreexecutor.RequestAfterAuthInterceptRequest) coreexecutor.RequestAfterAuthInterceptResponse {
		resp := host.InterceptRequestAfterAuth(ctx, pluginapi.RequestInterceptRequest{
			SourceFormat:   req.SourceFormat.String(),
			ToFormat:       req.ToFormat.String(),
			Model:          req.Model,
			RequestedModel: req.RequestedModel,
			Stream:         req.Stream,
			Headers:        req.Headers,
			Body:           req.Body,
			Metadata:       req.Metadata,
		})
		return coreexecutor.RequestAfterAuthInterceptResponse{
			Path:            resp.Path,
			Headers:         resp.Headers,
			Body:            resp.Body,
			ClearHeaders:    resp.ClearHeaders,
			Terminate:       resp.Terminate,
			TerminateScope:  resp.TerminateScope,
			StatusCode:      resp.StatusCode,
			ResponseHeaders: resp.ResponseHeaders,
			ResponseBody:    resp.ResponseBody,
		}
	}

	run := func(ua string) (coreexecutor.Response, error) {
		headers := http.Header{}
		if ua != "" {
			headers.Set("User-Agent", ua)
		}
		return manager.Execute(context.Background(), []string{provider}, coreexecutor.Request{Model: model}, coreexecutor.Options{
			SourceFormat:                sdktranslator.FromString("openai"),
			Headers:                     headers,
			RequestAfterAuthInterceptor: afterAuthBridge,
		})
	}

	// 1. Disallowed UA with ua_on_mismatch=reject -> direct HTTP 403, zero upstream calls, zero cooldown.
	_, errExec := run("curl/8.7.1")
	if errExec == nil {
		t.Fatal("expected 403 error for disallowed User-Agent")
	}
	statusCoder, okStatus := errExec.(interface{ StatusCode() int })
	if !okStatus || statusCoder.StatusCode() != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 status error, got %T: %v", errExec, errExec)
	}
	if calls := executor.Calls(); len(calls) != 0 {
		t.Fatalf("expected 0 upstream calls on 403 reject, got %v", calls)
	}
	if lockedAuth, _ := manager.GetByID(lockedID); lockedAuth == nil || lockedAuth.Unavailable || !lockedAuth.NextRetryAfter.IsZero() {
		t.Fatalf("403 UA rejection must not cool down locked credential: %+v", lockedAuth)
	}

	// 2. Allowed UA -> succeeds on highest-priority locked credential.
	respOK, errExec := run("opencode/1.4.2")
	if errExec != nil {
		t.Fatalf("expected allowed UA to succeed, got %v", errExec)
	}
	if string(respOK.Payload) != "ok:"+lockedID {
		t.Fatalf("payload = %q, want ok:%s", string(respOK.Payload), lockedID)
	}

	// 3. Reconfigure live to ua_on_mismatch=fallback -> skips lockedID with zero cooldown and routes to openID.
	executor.Reset()
	applyPluginYAML(host, `
enabled: true
priority: 100
ua_whitelist_enabled: true
ua_whitelist_targets: "antigravity-locked-*.json"
ua_whitelist_patterns: "opencode/*"
ua_on_mismatch: fallback
`)
	respFallback, errExec := run("curl/8.7.1")
	if errExec != nil {
		t.Fatalf("expected fallback mode to succeed on unprotected credential, got %v", errExec)
	}
	if string(respFallback.Payload) != "ok:"+openID {
		t.Fatalf("payload = %q, want ok:%s", string(respFallback.Payload), openID)
	}
	if calls := executor.Calls(); len(calls) != 1 || calls[0] != openID {
		t.Fatalf("expected only unprotected credential called, got %v", calls)
	}

	// 3b. Reconfigure fallback to protect ALL antigravity OAuth credentials -> all refused -> returns HTTP 403.
	executor.Reset()
	applyPluginYAML(host, `
enabled: true
priority: 100
ua_whitelist_enabled: true
ua_whitelist_targets: "oauth:antigravity"
ua_whitelist_patterns: "opencode/*"
ua_on_mismatch: fallback
`)
	_, errAllRefused := run("curl/8.7.1")
	if errAllRefused == nil {
		t.Fatal("expected 403 when every candidate is refused in fallback mode")
	}
	allRefusedStatus, okAllStatus := errAllRefused.(interface{ StatusCode() int })
	if !okAllStatus || allRefusedStatus.StatusCode() != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 when all candidates refused, got %T: %v", errAllRefused, errAllRefused)
	}
	if calls := executor.Calls(); len(calls) != 0 {
		t.Fatalf("expected 0 upstream calls when all candidates refused, got %v", calls)
	}

	// 4. Verify request.intercept_before is a no-op with body omitted.
	beforeResp := host.InterceptRequestBeforeAuth(context.Background(), pluginapi.RequestInterceptRequest{
		SourceFormat: "openai",
		Model:        model,
		Headers:      http.Header{"User-Agent": {"curl/8.7.1"}},
		Body:         []byte(`{"model":"test"}`),
	})
	if beforeResp.Terminate || len(beforeResp.Body) != 0 {
		t.Fatalf("expected no-op before-auth response, got %+v", beforeResp)
	}

	// Verify 403 JSON payload structure.
	var parsed map[string]map[string]string
	if errJSON := json.Unmarshal(uaForbiddenBody, &parsed); errJSON != nil || parsed["error"]["code"] != uaRejectCode {
		t.Fatalf("unexpected uaForbiddenBody: %s (err=%v)", string(uaForbiddenBody), errJSON)
	}
}
