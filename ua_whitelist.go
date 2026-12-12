package main

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/MoeForge/moego/json"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"gopkg.in/yaml.v3"
)

const (
	UAOnMismatchReject   = "reject"
	UAOnMismatchFallback = "fallback"

	uaRejectCode    = "user_agent_not_allowed"
	uaRejectMessage = "User-Agent is not allowed for this credential"

	// DefaultUASubstituteValue is the outbound User-Agent used when
	// ua_substitute_value is left empty/unset. It matches the official
	// Antigravity CLI fingerprint of the 1.5.30 client on Windows amd64.
	DefaultUASubstituteValue = "antigravity/cli/1.5.30 (os_type=windows; arch=amd64; aidev_client)"
)

// StringList accepts either a YAML string sequence or a comma/newline-delimited scalar string,
// so the same configuration field works in both config.yaml and the CPAMC form UI.
type StringList []string

// UnmarshalYAML decodes a YAML sequence or delimited scalar string into trimmed non-empty entries.
func (s *StringList) UnmarshalYAML(value *yaml.Node) error {
	if value == nil || value.Kind == 0 || value.Tag == "!!null" {
		*s = nil
		return nil
	}
	switch value.Kind {
	case yaml.SequenceNode:
		var items []string
		if err := value.Decode(&items); err != nil {
			return err
		}
		out := make([]string, 0, len(items))
		for _, item := range items {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		*s = out
		return nil
	case yaml.ScalarNode:
		var raw string
		if err := value.Decode(&raw); err != nil {
			return err
		}
		*s = splitDelimitedPatterns(raw)
		return nil
	default:
		return fmt.Errorf("expected string or string list")
	}
}

func splitDelimitedPatterns(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// If newlines are present, split by lines so regex quantifiers like {1,3} keep their commas intact.
	if strings.ContainsAny(raw, "\r\n") {
		lines := strings.FieldsFunc(raw, func(r rune) bool { return r == '\r' || r == '\n' })
		out := make([]string, 0, len(lines))
		for _, line := range lines {
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				out = append(out, trimmed)
			}
		}
		return out
	}
	// Single-line comma-separated values: avoid splitting commas inside {...} regex quantifiers.
	var out []string
	var buf strings.Builder
	braceDepth := 0
	for _, r := range raw {
		switch r {
		case '{':
			braceDepth++
			buf.WriteRune(r)
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
			buf.WriteRune(r)
		case ',':
			if braceDepth == 0 {
				if trimmed := strings.TrimSpace(buf.String()); trimmed != "" {
					out = append(out, trimmed)
				}
				buf.Reset()
				continue
			}
			buf.WriteRune(r)
		default:
			buf.WriteRune(r)
		}
	}
	if trimmed := strings.TrimSpace(buf.String()); trimmed != "" {
		out = append(out, trimmed)
	}
	return out
}

// UARuleConfig defines an optional multi-batch credential-to-User-Agent whitelist rule in config.yaml.
type UARuleConfig struct {
	Targets    StringList `yaml:"targets" json:"targets"`
	Allow      StringList `yaml:"allow" json:"allow"`
	OnMismatch string     `yaml:"on_mismatch" json:"on_mismatch"`
}

type targetMatchKind uint8

const (
	targetMatchAny targetMatchKind = iota
	targetMatchIDOrIndex
	targetMatchID
	targetMatchIndex
	targetMatchProvider
	targetMatchOAuthProvider
)

type compiledTargetMatcher struct {
	kind    targetMatchKind
	pattern []rune
}

type compiledUAMatcher struct {
	regex *regexp.Regexp
	glob  []rune
}

type compiledUARule struct {
	targets    []compiledTargetMatcher
	allow      []compiledUAMatcher
	onMismatch string
}

var uaForbiddenBody = mustMarshalUAForbiddenBody()

func mustMarshalUAForbiddenBody() []byte {
	payload := map[string]any{
		"error": map[string]any{
			"type":    "permission_error",
			"code":    uaRejectCode,
			"message": uaRejectMessage,
		},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return []byte(`{"error":{"type":"permission_error","code":"user_agent_not_allowed","message":"User-Agent is not allowed for this credential"}}`)
	}
	return raw
}

// normalizeUASubstitutionConfig trims the substitution value, restoring the
// built-in default when it is blank, and rejects values that could break the
// HTTP header wire format (CR/LF/NUL) or grow unboundedly.
func normalizeUASubstitutionConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	value := strings.TrimSpace(cfg.UASubstituteValue)
	if value == "" {
		value = DefaultUASubstituteValue
	}
	if len(value) > maxUASubstituteValueBytes {
		return fmt.Errorf("ua_substitute_value is too long: %d bytes (max %d)", len(value), maxUASubstituteValueBytes)
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("ua_substitute_value must not contain CR, LF or NUL characters")
	}
	cfg.UASubstituteValue = value
	return nil
}

const maxUASubstituteValueBytes = 512

// effectiveUASubstituteValue returns the User-Agent this plugin sends in
// RequestInterceptResponse.Headers when substitution is enabled: the
// configured value, or the built-in default when blank/unset.
// It is empty when substitution is disabled.
func (cfg Config) effectiveUASubstituteValue() string {
	if !cfg.UASubstituteEnabled {
		return ""
	}
	value := strings.TrimSpace(cfg.UASubstituteValue)
	if value == "" {
		value = DefaultUASubstituteValue
	}
	return value
}

func normalizeUAOnMismatch(raw, fallback string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return fallback, nil
	}
	switch v {
	case UAOnMismatchReject, UAOnMismatchFallback:
		return v, nil
	default:
		return "", fmt.Errorf("invalid ua_on_mismatch %q: expected %q or %q", raw, UAOnMismatchReject, UAOnMismatchFallback)
	}
}

func compileUAWhitelistConfig(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	defaultAction, err := normalizeUAOnMismatch(cfg.UAOnMismatch, UAOnMismatchReject)
	if err != nil {
		return err
	}
	cfg.UAOnMismatch = defaultAction

	rules := make([]compiledUARule, 0, len(cfg.UARules)+1)
	for i, rule := range cfg.UARules {
		compiled, errCompile := compileSingleUARule(rule, defaultAction)
		if errCompile != nil {
			return fmt.Errorf("ua_rules[%d]: %w", i, errCompile)
		}
		rules = append(rules, compiled)
	}

	// Include the flat CPAMC-friendly rule when configured, or as the sole rule when ua_rules is empty.
	if len(cfg.UARules) == 0 || len(cfg.UAWhitelistTargets) > 0 || len(cfg.UAWhitelistPatterns) > 0 {
		flatRule, errCompile := compileSingleUARule(UARuleConfig{
			Targets:    cfg.UAWhitelistTargets,
			Allow:      cfg.UAWhitelistPatterns,
			OnMismatch: defaultAction,
		}, defaultAction)
		if errCompile != nil {
			return errCompile
		}
		rules = append(rules, flatRule)
	}

	cfg.compiledUARules = rules
	return nil
}

func compileSingleUARule(rule UARuleConfig, defaultAction string) (compiledUARule, error) {
	action, err := normalizeUAOnMismatch(rule.OnMismatch, defaultAction)
	if err != nil {
		return compiledUARule{}, err
	}

	var targets []compiledTargetMatcher
	if len(rule.Targets) == 0 {
		targets = []compiledTargetMatcher{{kind: targetMatchAny}}
	} else {
		targets = make([]compiledTargetMatcher, 0, len(rule.Targets))
		for _, rawTarget := range rule.Targets {
			matcher := compileTargetMatcher(rawTarget)
			if matcher != nil {
				targets = append(targets, *matcher)
			}
		}
		if len(targets) == 0 {
			targets = []compiledTargetMatcher{{kind: targetMatchAny}}
		}
	}

	allow := make([]compiledUAMatcher, 0, len(rule.Allow))
	for _, rawPattern := range rule.Allow {
		trimmed := strings.TrimSpace(rawPattern)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "re:") || strings.HasPrefix(trimmed, "RE:") {
			expr := strings.TrimSpace(trimmed[3:])
			if expr == "" {
				return compiledUARule{}, fmt.Errorf("empty regex pattern %q", rawPattern)
			}
			re, errRe := regexp.Compile(expr)
			if errRe != nil {
				return compiledUARule{}, fmt.Errorf("invalid regex pattern %q: %w", rawPattern, errRe)
			}
			allow = append(allow, compiledUAMatcher{regex: re})
			continue
		}
		allow = append(allow, compiledUAMatcher{glob: []rune(strings.ToLower(trimmed))})
	}

	return compiledUARule{
		targets:    targets,
		allow:      allow,
		onMismatch: action,
	}, nil
}

func compileTargetMatcher(raw string) *compiledTargetMatcher {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if trimmed == "*" {
		return &compiledTargetMatcher{kind: targetMatchAny}
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "oauth:"):
		pat := strings.TrimSpace(lower[len("oauth:"):])
		if pat == "" {
			pat = "*"
		}
		return &compiledTargetMatcher{kind: targetMatchOAuthProvider, pattern: []rune(pat)}
	case strings.HasPrefix(lower, "provider:"):
		pat := strings.TrimSpace(lower[len("provider:"):])
		if pat == "" {
			return nil
		}
		return &compiledTargetMatcher{kind: targetMatchProvider, pattern: []rune(pat)}
	case strings.HasPrefix(lower, "format:"):
		pat := strings.TrimSpace(lower[len("format:"):])
		if pat == "" {
			return nil
		}
		return &compiledTargetMatcher{kind: targetMatchProvider, pattern: []rune(pat)}
	case strings.HasPrefix(lower, "index:"):
		pat := strings.TrimSpace(lower[len("index:"):])
		if pat == "" {
			return nil
		}
		return &compiledTargetMatcher{kind: targetMatchIndex, pattern: []rune(pat)}
	case strings.HasPrefix(lower, "id:"):
		pat := strings.TrimSpace(lower[len("id:"):])
		if pat == "" {
			return nil
		}
		return &compiledTargetMatcher{kind: targetMatchID, pattern: []rune(pat)}
	default:
		return &compiledTargetMatcher{kind: targetMatchIDOrIndex, pattern: []rune(lower)}
	}
}

func (m compiledTargetMatcher) matches(authIDLower, authIndexLower, providerLower string) bool {
	switch m.kind {
	case targetMatchAny:
		return true
	case targetMatchID:
		return authIDLower != "" && globMatchRunes(m.pattern, []rune(authIDLower))
	case targetMatchIndex:
		return authIndexLower != "" && globMatchRunes(m.pattern, []rune(authIndexLower))
	case targetMatchProvider:
		return providerLower != "" && globMatchRunes(m.pattern, []rune(providerLower))
	case targetMatchOAuthProvider:
		if !isOAuthCredentialID(authIDLower) {
			return false
		}
		if len(m.pattern) == 1 && m.pattern[0] == '*' {
			return true
		}
		return providerLower != "" && globMatchRunes(m.pattern, []rune(providerLower))
	case targetMatchIDOrIndex:
		if authIDLower != "" && globMatchRunes(m.pattern, []rune(authIDLower)) {
			return true
		}
		return authIndexLower != "" && globMatchRunes(m.pattern, []rune(authIndexLower))
	default:
		return false
	}
}

func isOAuthCredentialID(authIDLower string) bool {
	return strings.HasSuffix(authIDLower, ".json")
}

func (m compiledUAMatcher) matches(uaRaw, uaLower string) bool {
	if m.regex != nil {
		return m.regex.MatchString(uaRaw)
	}
	return globMatchRunes(m.glob, []rune(uaLower))
}

func (r compiledUARule) matchesTarget(authIDLower, authIndexLower, providerLower string) bool {
	for _, target := range r.targets {
		if target.matches(authIDLower, authIndexLower, providerLower) {
			return true
		}
	}
	return false
}

func (r compiledUARule) allowsUserAgents(userAgents []string) bool {
	if len(r.allow) == 0 || len(userAgents) == 0 {
		return false
	}
	// Every present User-Agent header value must be non-empty and satisfy at least one allow rule,
	// preventing multi-header smuggling.
	for _, ua := range userAgents {
		trimmed := strings.TrimSpace(ua)
		if trimmed == "" {
			return false
		}
		lower := strings.ToLower(trimmed)
		matched := false
		for _, allow := range r.allow {
			if allow.matches(trimmed, lower) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// InterceptAfterAuth enforces credential-scoped User-Agent whitelists after CPA has selected
// the target credential (including after scheduler plugins such as key-router), and
// optionally substitutes the outbound User-Agent for antigravity targets.
//
// Order matters: the whitelist decision is made on the *original* inbound
// User-Agent first. Only requests that pass (or are not targeted) reach the
// substitution step, and substitution only applies when the selected upstream
// format is antigravity. A terminated (403) response never carries the
// substituted header.
func InterceptAfterAuth(req pluginapi.RequestInterceptRequest, cfg Config) pluginapi.RequestInterceptResponse {
	provider := strings.ToLower(strings.TrimSpace(req.ToFormat))

	if cfg.UAWhitelistEnabled && len(cfg.compiledUARules) > 0 {
		authID := strings.ToLower(strings.TrimSpace(metadataString(req.Metadata, coreexecutor.SelectedAuthMetadataKey)))
		authIndex := strings.ToLower(strings.TrimSpace(metadataString(req.Metadata, coreexecutor.SelectedAuthIndexMetadataKey)))

		var matchedRule *compiledUARule
		for i := range cfg.compiledUARules {
			if cfg.compiledUARules[i].matchesTarget(authID, authIndex, provider) {
				matchedRule = &cfg.compiledUARules[i]
				break
			}
		}
		if matchedRule != nil {
			userAgents := extractUserAgentValues(req.Headers)
			if !matchedRule.allowsUserAgents(userAgents) {
				scope := "request"
				if matchedRule.onMismatch == UAOnMismatchFallback {
					scope = "credential"
				}
				return pluginapi.RequestInterceptResponse{
					Terminate:      true,
					TerminateScope: scope,
					StatusCode:     http.StatusForbidden,
					ResponseHeaders: http.Header{
						"Content-Type": {"application/json; charset=utf-8"},
					},
					ResponseBody: uaForbiddenBody,
				}
			}
		}
	}

	if value := cfg.effectiveUASubstituteValue(); value != "" && provider == "antigravity" {
		return pluginapi.RequestInterceptResponse{
			Headers: http.Header{
				"User-Agent": {value},
			},
		}
	}
	return pluginapi.RequestInterceptResponse{}
}

func metadataString(meta map[string]any, key string) string {
	if meta == nil {
		return ""
	}
	val, ok := meta[key]
	if !ok || val == nil {
		return ""
	}
	s, _ := val.(string)
	return s
}

func extractUserAgentValues(headers http.Header) []string {
	if len(headers) == 0 {
		return nil
	}
	var values []string
	for k, vals := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "user-agent") {
			values = append(values, vals...)
		}
	}
	return values
}

// globMatchRunes performs standard '*' (0+ any rune) and '?' (single rune) wildcard matching.
func globMatchRunes(pattern, text []rune) bool {
	pIdx, tIdx := 0, 0
	starIdx, matchIdx := -1, 0
	for tIdx < len(text) {
		if pIdx < len(pattern) && (pattern[pIdx] == '?' || pattern[pIdx] == text[tIdx]) {
			pIdx++
			tIdx++
		} else if pIdx < len(pattern) && pattern[pIdx] == '*' {
			starIdx = pIdx
			matchIdx = tIdx
			pIdx++
		} else if starIdx != -1 {
			pIdx = starIdx + 1
			matchIdx++
			tIdx = matchIdx
		} else {
			return false
		}
	}
	for pIdx < len(pattern) && pattern[pIdx] == '*' {
		pIdx++
	}
	return pIdx == len(pattern)
}
