package main

/*
#include <limits.h>
#include <stdlib.h>
#include "native.h"
*/
import "C"

import (
	"sync/atomic"
	"unsafe"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

var activeConfig atomic.Pointer[Config]

func init() {
	cfg := DefaultConfig()
	activeConfig.Store(&cfg)
}

type envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *envelopeError  `json:"error,omitempty"`
}

type envelopeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type lifecycleRequest struct {
	ConfigYAML []byte `json:"config_yaml"`
}

type registration struct {
	SchemaVersion uint32                 `json:"schema_version"`
	Metadata      pluginapi.Metadata     `json:"metadata"`
	Capabilities  registrationCapability `json:"capabilities"`
}

type registrationCapability struct {
	RequestNormalizer                bool `json:"request_normalizer"`
	RequestInterceptor               bool `json:"request_interceptor"`
	RequestInterceptorOmitBodyBefore bool `json:"request_interceptor_omit_body_before,omitempty"`
	RequestInterceptorOmitBodyAfter  bool `json:"request_interceptor_omit_body_after,omitempty"`
}

func main() {}

//export cliproxyPluginInit
func cliproxyPluginInit(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) C.int {
	if host == nil || host.abi_version != C.uint32_t(pluginabi.ABIVersion) || plugin == nil {
		return 1
	}
	plugin.abi_version = C.uint32_t(pluginabi.ABIVersion)
	plugin.call = C.cliproxy_plugin_call_fn(C.cliproxyPluginCall)
	plugin.free_buffer = C.cliproxy_plugin_free_fn(C.cliproxyPluginFree)
	plugin.shutdown = C.cliproxy_plugin_shutdown_fn(C.cliproxyPluginShutdown)
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) C.int {
	if response == nil {
		return 1
	}
	response.ptr = nil
	response.len = 0
	if method == nil {
		writeResponse(response, errorEnvelope("invalid_method", "method is required"))
		return 1
	}
	// C.GoBytes takes a C.int, while the ABI uses size_t. Reject lengths
	// that would truncate before converting or reading from the pointer.
	if requestLen > C.size_t(C.INT_MAX) || (request == nil && requestLen != 0) {
		writeResponse(response, errorEnvelope("invalid_request", "invalid request buffer"))
		return 1
	}
	var requestBytes []byte
	if requestLen > 0 {
		requestBytes = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	raw, errHandle := handleMethod(C.GoString(method), requestBytes)
	if errHandle != nil {
		writeResponse(response, errorEnvelope("plugin_error", errHandle.Error()))
		return 1
	}
	writeResponse(response, raw)
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {}

func handleMethod(method string, request []byte) ([]byte, error) {
	switch method {
	case pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure:
		if err := configure(request); err != nil {
			return nil, err
		}
		return okEnvelope(pluginRegistration())
	case pluginabi.MethodRequestNormalize:
		return handleNormalizeRequest(request)
	case pluginabi.MethodRequestInterceptBefore:
		return okEnvelope(pluginapi.RequestInterceptResponse{})
	case pluginabi.MethodRequestInterceptAfter:
		return handleInterceptAfterRequest(request)
	default:
		return errorEnvelope("unknown_method", "unknown method: "+method), nil
	}
}

func configure(raw []byte) error {
	var req lifecycleRequest
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &req); err != nil {
			return err
		}
	}
	cfg, err := DecodeConfig(req.ConfigYAML)
	if err != nil {
		return err
	}
	activeConfig.Store(&cfg)
	return nil
}

func currentConfig() Config {
	if ptr := activeConfig.Load(); ptr != nil {
		return *ptr
	}
	return DefaultConfig()
}

func handleNormalizeRequest(raw []byte) ([]byte, error) {
	var req pluginapi.RequestTransformRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	updated, _ := NormalizeTransform(req, currentConfig())
	return okEnvelope(pluginapi.PayloadResponse{Body: updated})
}

func handleInterceptAfterRequest(raw []byte) ([]byte, error) {
	var req pluginapi.RequestInterceptRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	resp := InterceptAfterAuth(req, currentConfig())
	return okEnvelope(resp)
}

func pluginRegistration() registration {
	return registration{
		SchemaVersion: pluginabi.SchemaVersion,
		Metadata: pluginapi.Metadata{
			Name:             pluginDisplayName,
			Version:          pluginVersion,
			Author:           "ukiyo-dev",
			GitHubRepository: "https://github.com/ukiyo-dev/antigravity-prompt-bridge",
			ConfigFields: []pluginapi.ConfigField{
				{
					Name:        "mode",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     ModeAlways,
					EnumValues:  []string{ModeAlways, ModeSmart},
					Description: "提示词移位策略：always 移动所有符合条件的非空系统提示词；smart 仅移动达到字节阈值或被识别为编程代理提示词的内容。",
				},
				{
					Name:        "ack_language",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     AckLangAuto,
					EnumValues:  []string{AckLangAuto, AckLangEN, AckLangZH},
					Description: "插入的确认语使用哪种语言：auto 根据被移位的提示词自动判断，en 使用英文，zh 使用中文。不影响模型正常回复的语言。",
				},
				{
					Name:        "custom_ack_text",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "自定义插入的确认语。非空时优先于 ack_language；留空则使用内置确认语。",
				},
				{
					Name:        "smart_min_bytes",
					Type:        pluginapi.ConfigFieldTypeInteger,
					Default:     defaultSmartMinBytes,
					Description: "smart 模式判断长提示词的字节阈值，默认 1200。识别到编程代理提示词时，即使未达到阈值也会移位。",
				},
				{
					Name:        "prefix_when_empty",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "开启后，即使请求没有系统指令，也会插入 296 字节的 Antigravity 身份前缀。",
				},
				{
					Name:        "split_tool_groups",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "开启后，将包含多个函数声明的工具组拆成多个工具组，每组仅保留一个函数声明，采用 CLI 1.5.11 及以上版本的布局。",
				},
				{
					Name:        "ua_whitelist_enabled",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "开启后，对匹配目标的凭证校验入站 User-Agent 白名单，未命中时拒绝请求并返回 403。",
				},
				{
					Name:        "ua_whitelist_targets",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "受 UA 白名单保护的凭证匹配规则，逗号或换行分隔，支持通配符星号、oauth:渠道名、provider:渠道名或 auth_index；留空表示匹配全部已选凭证。",
				},
				{
					Name:        "ua_whitelist_patterns",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     "",
					Description: "允许通过的客户端 User-Agent 白名单，逗号或换行分隔，支持星号与问号通配符以及 re: 前缀正则；留空时命中目标凭证将全部拒绝。",
				},
				{
					Name:        "ua_on_mismatch",
					Type:        pluginapi.ConfigFieldTypeEnum,
					Default:     UAOnMismatchReject,
					EnumValues:  []string{UAOnMismatchReject, UAOnMismatchFallback},
					Description: "UA 未命中白名单时的策略：reject 立即拦截并返回 403；fallback 跳过受限凭证继续尝试其他凭证，无可用凭证时仍返回 403。",
				},
				{
					Name:        "ua_substitute_enabled",
					Type:        pluginapi.ConfigFieldTypeBoolean,
					Default:     false,
					Description: "开启后，在校验通过后将发往 Antigravity 上游的 User-Agent 替换为 ua_substitute_value（仅对 antigravity 目标生效）。注意：当前 CPA 构建的 Antigravity 执行器会以 resolveUserAgent(auth) 覆盖该头，最终值取决于凭证的 user_agent 属性或 header:User-Agent 自定义头。",
				},
				{
					Name:        "ua_substitute_value",
					Type:        pluginapi.ConfigFieldTypeString,
					Default:     DefaultUASubstituteValue,
					Description: "出站 User-Agent 替换值。留空时使用内置默认：antigravity/cli/1.5.30 (os_type=windows; arch=amd64; aidev_client)。禁止包含 CR/LF/NUL，最长 512 字节。",
				},
			},
		},
		Capabilities: registrationCapability{
			RequestNormalizer:                true,
			RequestInterceptor:               true,
			RequestInterceptorOmitBodyBefore: true,
			RequestInterceptorOmitBodyAfter:  true,
		},
	}
}

func okEnvelope(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.Marshal(envelope{OK: true, Result: raw})
}

func errorEnvelope(code, message string) []byte {
	raw, _ := json.Marshal(envelope{OK: false, Error: &envelopeError{Code: code, Message: message}})
	return raw
}

func writeResponse(response *C.cliproxy_buffer, raw []byte) {
	if response == nil || len(raw) == 0 {
		return
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
}
