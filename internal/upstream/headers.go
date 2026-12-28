// Package headers 构造三类上游请求头（common / chat / billing / refresh）。
// 规则来自 docs/api-reference.md §0/§4/§6。
package upstream

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/session"
)

const (
	// defaultClientVersion 出站 WorkBuddy 客户端版本段（UA 的 `WorkBuddy/<ver>` 与
	// 白名单头组的 X-IDE-Version）。对齐官方 WorkBuddy Desktop **CN** 分发包版本
	// （/tmp/wb-ua-fp/step1-fingerprint.md §1.2：WORKBUDDY_CLIENT_VERSION = 桌面端
	// package.json version，即分发包自身版本）。5.13.2 = 2026-12 官方国内版最新版。
	// global 账号不用这个值，见 defaultClientVersionGlobal /
	// clientVersionFor。config upstream.client_version 可覆盖（空 = 内置默认）。
	defaultClientVersion = "5.13.2"
	// defaultClientVersionGlobal 国际版（realm=global）桌面端版本段。官方全球包与
	// 国内包分开发版、版本号不齐（国际版 5.12.5 稍落后国内 5.13.2），UA 里的
	// `WorkBuddy/<ver>` 与 `WorkBuddy AI/<ver>` 两段都用它。
	defaultClientVersionGlobal = "5.12.5"
	// defaultCliVersion 出站 UA 中 `CLI/<ver>` 段版本。对齐官方内置 CLI
	// （step1 §1.4：cli/package.json publishConfig.customPackage version
	// → resolveBundledCliUserAgent() 返回 CLI/<ver>）。2.185.0 = 国内版 5.13.2
	// 内置 CLI 版本；config upstream.cli_version 可覆盖（空 = 内置默认）。
	defaultCliVersion = "2.185.0"
	// defaultCliVersionGlobal 国际版内置 CLI 版本（国际版 5.12.5 内置 CLI 2.181.0）。
	defaultCliVersionGlobal = "2.181.0"
	// defaultStainlessPackageVersion 官方对话请求携带的 OpenAI Node SDK
	// X-Stainless-Package-Version 版本（CN 与 Global 对话路径均注入）。
	defaultStainlessPackageVersion = "7.39.0"

	originRefererCN     = "https://www.codebuddy.cn"
	originRefererGlobal = "https://www.workbuddy.ai"
)

// parseHost 从完整 URL 或域名字符串解析主机名（Host/Hostname，不含端口与 scheme）。
func parseHost(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	if !strings.Contains(rawURL, "://") {
		rawURL = "https://" + rawURL
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	if h := u.Hostname(); h != "" {
		return h
	}
	return u.Host
}

// originRefererFor 按账号 realm 返回 Origin/Referer 基础域：
// global → 动态取 c.globalChatBase()（空则内置默认 https://www.workbuddy.ai）；cn（含全局开关未开）→ https://www.codebuddy.cn。
func (c *Client) originRefererFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		base := defaultGlobalBase
		if c != nil {
			base = c.globalChatBase()
		}
		return strings.TrimRight(base, "/")
	}
	return originRefererCN
}

// originRefererFor 包级兼容辅助（无 Client 实例时回落默认 Client）。
func originRefererFor(a *auth.Auth) string {
	var c *Client
	return c.originRefererFor(a)
}

// globalDomain 返回 global chat 出站声明的域名（X-Domain 取值）。
// 优先提取 c.globalChatBase() 的 Host；无法提取时回退到 a.DomainValue() 或内置默认。
func (c *Client) globalDomain(a *auth.Auth) string {
	base := defaultGlobalBase
	if c != nil {
		base = c.globalChatBase()
	}
	if h := parseHost(base); h != "" {
		return h
	}
	if a != nil {
		if d := strings.TrimSpace(a.DomainValue()); d != "" {
			if h := parseHost(d); h != "" {
				return h
			}
		}
	}
	return "www.workbuddy.ai"
}

// globalBillingDomain 返回 global billing 出站声明的域名（X-Domain 取值）。
// 优先提取 c.globalBillingBase() 的 Host；无法提取时回退到 a.DomainValue() 或内置默认。
func (c *Client) globalBillingDomain(a *auth.Auth) string {
	base := defaultGlobalBase
	if c != nil {
		base = c.globalBillingBase()
	}
	if h := parseHost(base); h != "" {
		return h
	}
	if a != nil {
		if d := strings.TrimSpace(a.DomainValue()); d != "" {
			if h := parseHost(d); h != "" {
				return h
			}
		}
	}
	return "www.workbuddy.ai"
}

// clientVersionFor 生效的 WorkBuddy 客户端版本（按账号域自适应）：
//  1. Client.ClientVersion 非空 → 用户显式覆盖，CN/global 同值（用户自己对齐了某个版本）；
//  2. 账号为 global → defaultClientVersionGlobal（5.12.4，国际版桌面包版本）；
//  3. 其它（CN / a == nil）→ defaultClientVersion（5.13.1，国内版桌面包版本）。
//
// 为什么按域分流：官方国内版与国际版是两条独立发版线，版本号不齐。用国际版版本号
// 冒充国内客户端（或反之）会让 UA 与账号所属渠道对不上，是上游风控的噪音源。
func (c *Client) clientVersionFor(a *auth.Auth) string {
	if c != nil && c.ClientVersion != "" {
		return c.ClientVersion
	}
	if a != nil && a.IsGlobal() {
		return defaultClientVersionGlobal
	}
	return defaultClientVersion
}

// clientVersion 无账号上下文的客户端版本（CN 形态，零回归兼容既有调用/测试）。
func (c *Client) clientVersion() string {
	return c.clientVersionFor(nil)
}

// cliVersionFor 生效的 CLI 版本（按账号域自适应）：
//  1. Client.CliVersion 非空 → 用户显式覆盖，CN/global 同值；
//  2. 账号为 global → defaultCliVersionGlobal（2.181.0，国际版 5.12.4 内置 CLI）；
//  3. 其它（CN / a == nil）→ defaultCliVersion（2.185.0，国内版 5.13.1 内置 CLI）。
func (c *Client) cliVersionFor(a *auth.Auth) string {
	if c != nil && c.CliVersion != "" {
		return c.CliVersion
	}
	if a != nil && a.IsGlobal() {
		return defaultCliVersionGlobal
	}
	return defaultCliVersion
}

// cliVersion 无账号上下文的 CLI 版本（CN 形态，零回归兼容既有调用/测试）。
func (c *Client) cliVersion() string {
	return c.cliVersionFor(nil)
}

// defaultWorkBuddyUAFor 组装默认客户端出站 UA（官方桌面端 RestOperations 层形状）：
// `WorkBuddy/<clientVersion> <platform>/<clientVersion> CLI/<cliVersion>`
// （step1 §1.3：applicationName/version + platform/version + CLI/<cliVersion>）。
// 平台段（第二段）品牌按 realm 切换——CN 用 applicationName 同值 `WorkBuddy`，
// global 用官方国际版 productName `WorkBuddy AI`（intl 项目逆向证据
// ANALYSIS-global-chat-solutions.md：`WorkBuddy/<v> WorkBuddy AI/<v> CLI/<v>`）。
// 版本段同样按 realm 取：CN → 5.13.1/CLI 2.185.0，global → 5.12.4/CLI 2.181.0
// （见 clientVersionFor / cliVersionFor）。
// global 账号送错平台段（`WorkBuddy` 非 `WorkBuddy AI`）可能触发上游 403 code 11140
// "request illegal" 风控。官方无任何 UA 随机化（step1 §4），故默认确定性。
// realm 判定委托 auth.Realm()（含全局开关逃生门）。
func (c *Client) defaultWorkBuddyUAFor(a *auth.Auth) string {
	v := c.clientVersionFor(a)
	platform := "WorkBuddy"
	if a != nil && a.IsGlobal() {
		platform = "WorkBuddy AI"
	}
	return "WorkBuddy/" + v + " " + platform + "/" + v + " CLI/" + c.cliVersionFor(a)
}

// defaultWorkBuddyUA 返回 CN 形态的默认 UA（默认账号形态即 CN，零回归兼容既有调用/测试）。
func (c *Client) defaultWorkBuddyUA() string {
	return c.defaultWorkBuddyUAFor(nil)
}

// userAgent 返回当前出站 UA（客户端出站路径：chat/refresh/FetchModels）。
// 优先级：Client.UserAgent（config user_agent）显式覆盖 > 按账号 realm 的默认 WorkBuddy 三段式。
// 显式覆盖兼容既有覆盖逻辑：用户配了即以用户值为准（自定义品牌/版本），
// 未配则走官方桌面端默认形态（global 换 `WorkBuddy AI` 平台段）。
func (c *Client) userAgent(a *auth.Auth) string {
	if c != nil && c.UserAgent != "" {
		return c.UserAgent
	}
	// 身份预设优先于默认三段式（预设的 UA 与其头组是配套的，混用会重新变成"不一致"形态）。
	if preset, ok := c.identityPresetFor(); ok && preset.ua != "" {
		return preset.ua
	}
	return c.defaultWorkBuddyUAFor(a)
}

// billingUAFor 白名单类（billing/checkin/banner）出站 UA，按账号域取版本段。
// 语义对齐官方 application-manifest.js:27590-27601（banner 白名单接口显式头组）：
// 这类接口用单段 `WorkBuddy/<clientVersion>`（不带 CLI 段——官方 banner 显式覆写 UA
// 为 `WorkBuddy/<pkgVer>`，RestOperations 层的 CLI 扩展段被业务层固化覆盖掉）。
// 默认即生效（不再要求先配置 client_name），杜绝计费/签到/保活路径裸发 Go-http-client。
func (c *Client) billingUAFor(a *auth.Auth) string {
	return "WorkBuddy/" + c.clientVersionFor(a)
}

// DefaultLoginUA 返回按 realm 对齐官方当前版本的出站 UA，供 panel 与 cmd/login 复用，避免硬编码漂移。
func DefaultLoginUA(realm string) string {
	if strings.EqualFold(strings.TrimSpace(realm), "global") {
		return "WorkBuddy/" + defaultClientVersionGlobal + " WorkBuddy AI/" + defaultClientVersionGlobal + " CLI/" + defaultCliVersionGlobal
	}
	return "WorkBuddy/" + defaultClientVersion + " WorkBuddy/" + defaultClientVersion + " CLI/" + defaultCliVersion
}

// billingUA 无账号上下文的 billing UA（CN 形态，零回归兼容既有调用/测试）。
func (c *Client) billingUA() string {
	return c.billingUAFor(nil)
}

// resolveDeviceToken 解析本次请求的 X-Device-Token 取值。
// 优先级：auth.Auth.DeviceToken（每号）> Client.DeviceToken（config 全局）> 文件兜底。
// 三者皆空/读失败则返回空串（调用方不注入该头，优雅降级）。
// 为什么不放进 CommonHeaders：鉴权/刷新类头（refresh / FetchModels）给设备 token
// 无意义且可能被上游风控误判为异常客户端；只在 chat/billing 业务请求注入。
func (c *Client) resolveDeviceToken(a *auth.Auth) string {
	value, _ := c.deviceValue(a, false)
	return value
}

// injectDeviceToken 在 req 注入 X-Device-Token 头（仅当取到非空 token）。
func (c *Client) injectDeviceToken(req *http.Request, a *auth.Auth) {
	if tok := c.resolveDeviceToken(a); tok != "" {
		req.Header.Set("X-Device-Token", tok)
	}
}

// injectIdentityHeaders 对齐 5.13.x+ 官方桌面端个人/企业号身份头族：
//   - X-Auth-Method: bearer
//   - X-Userinfo:    base64({"uin":"<uid>","owner_uin"?:...,"token_source":"bearer"})
func (c *Client) injectIdentityHeaders(req *http.Request, a *auth.Auth) {
	if a == nil || a.UID == "" || a.AccessTokenValue() == "" {
		return
	}
	const method = "bearer"
	req.Header.Set("X-Auth-Method", method)
	payload := map[string]string{
		"uin":          a.UID,
		"token_source": method,
	}
	if ent := strings.TrimSpace(a.EnterpriseID); ent != "" {
		payload["owner_uin"] = ent
	}
	if raw, err := json.Marshal(payload); err == nil {
		req.Header.Set("X-Userinfo", base64.StdEncoding.EncodeToString(raw))
	}
}

// CommonHeaders 设置所有 API 共享的请求头。
func (c *Client) CommonHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Content-Type", "application/json")
	// Accept 非流式默认 application/json（D6：去掉宽松的 text/plain, */*）。
	// chat 路径在 ChatHeaders 覆盖为流式 event-stream。
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	origin := c.originRefererFor(a)
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	// User-Agent 按账号 realm 切换品牌段（global → `WorkBuddy AI`，见 defaultWorkBuddyUAFor）。
	req.Header.Set("User-Agent", c.userAgent(a))
	// X-CodeBuddy-Request: 1（官方客户端风控闸门头，所有 API 请求必带，D1）。
	req.Header.Set("X-CodeBuddy-Request", "1")
	// Accept-Language 按 realm 切（D5）：CN zh-CN，global en-US。官方客户端按账号域
	// 发对应语言标识，对齐避免上游风控按语言缺失误判。
	req.Header.Set("Accept-Language", acceptLanguageFor(a))
}

// acceptLanguageFor 按账号 realm 返回 Accept-Language：global → en-US，cn → zh-CN。
func acceptLanguageFor(a *auth.Auth) string {
	if a != nil && a.IsGlobal() {
		return "en-US"
	}
	return "zh-CN"
}

// injectCodeBuddyRequest 在 req 注入 X-CodeBuddy-Request: 1。
// billing 域未走 CommonHeaders，单独注入保证全出站覆盖。
func (c *Client) injectCodeBuddyRequest(req *http.Request) {
	req.Header.Set("X-CodeBuddy-Request", "1")
}

// injectGlobalChatHeaders global 账号（无企业 ID）的 chat 专属声明头，对齐 intl 项目
// （ANALYSIS-global-chat-solutions.md）：
//   - X-No-Enterprise-Id: 1  个人账号无企业 ID，显式声明（避免上游按缺省/可疑判定）
//   - X-Domain: 动态提取 globalDomain(a)（与 globalChatBase 同域）
//
// 仅 global realm 注入；CN 账号走既有 X-No-Department-Info 等分支，零回归。
func (c *Client) injectGlobalChatHeaders(req *http.Request, a *auth.Auth) {
	if a == nil || !a.IsGlobal() {
		return
	}
	req.Header.Set("X-No-Enterprise-Id", "1")
	req.Header.Set("X-Domain", c.globalDomain(a))
}

// ChatMeta 一次 chat 出站的会话头族元数据（issue #35：后台按 X-Conversation-Request-ID
// 聚合请求，官方客户端一次 user send 内所有 tool call/重试/换号复用同一个 ID）。
// handler 在轮转循环外生成 conversationID / conversationRequestID，循环内每次出站
// 复用同值；TraceID 透传入站值（空 = 回落 conversationRequestID）。
// messageID（消息级，每条独立）由 ChatHeaders 内部生成，无需外部可见。
type ChatMeta struct {
	ConversationID        string // X-Conversation-ID：body 提取的入站值，空则不发（透传优先，不伪造）
	ConversationRequestID string // X-Conversation-Request-ID / X-Root-Request-ID：聚合主键，必发
	TraceID               string // X-Trace-ID：入站透传值，空则回落 conversationRequestID

	// OutModel / OutEffort 由 ChatStream 回填「本次实际出站」的模型与思考档位
	// （非 nil 时写入）。调用方传指针，避免为两个诊断字段改签名。
	OutModel  *string
	OutEffort *string

	// ExtraConvKey 会话稳定键（handler 的 stickyKey）：非空时启用 extra_fields
	// （思考签名材料）缓存回填；空则完全跳过（行为与接入前一致）。
	ExtraConvKey string
	// SkipExtraFields 400 BAD_SIGNATURE 自愈重试时置 true：本次出站剥离缓存签名
	// （避免已失效的签名被再次回放导致同错）。
	SkipExtraFields bool
	// ExtraInjected 由 ChatStream 回填「本次实际注入的 extra_fields 条数」
	// （非 nil 时写入），供 handler 判定是否值得做剥离签名重试。
	ExtraInjected *int
	// ForceReplyAfterTools 为 true 时本次出站强制在 tool 尾巴后插入空 assistant
	// （11153 "must end with a user message" 自愈重试）。
	ForceReplyAfterTools bool
	// ReplyAfterToolsApplied 由 ChatStream 回填本次实际是否插入了桥接 assistant
	// （非 nil 时写入；每次调用都会先置 false，避免上一次尝试的陈旧值泄漏）。
	ReplyAfterToolsApplied *bool

	// ForceSystemFallback 调用方强制的动态 11128 降级档位（handler 重试阶梯设置）；
	// FallbackNone 时由 SystemFallbackStore 的既有学习结果决定。
	ForceSystemFallback SystemFallbackMode
	// SystemKeyHashOut 非 nil 时回填本次出站 system 指令指纹（空串 = 无有效 system）。
	SystemKeyHashOut *string
	// SystemFallbackApplied 非 nil 时回填本次**实际生效**的降级档位（FallbackNone = 未改写）。
	SystemFallbackApplied *SystemFallbackMode
	// CommaTouchedSystem 非 nil 时回填补逗号是否真的改到了 system/developer 文本。
	CommaTouchedSystem *bool
	// CanCommaPauseOut 非 nil 时回填「出站钩子内（sanitize/hideDSH 之后、降级改写之前）
	// 补逗号是否会生效」。handler 据此决定是否值得走 FallbackCommaPaused 一级：
	// 原始入站体上的 CanCommaPause 会被 sanitize 抹掉锚点而误报 true。
	CanCommaPauseOut *bool
	// CanReplyAfterToolsOut 非 nil 时回填「工具对归并/system 降级之后、replyAfterTools
	// 桥接之前，尾部是否为 tool -> user*」。handler 据此决定 11153 是否值得桥接重试。
	CanReplyAfterToolsOut *bool
}

// ChatHeaders 在 common 之上加 chat 专属的账号头。
// 缺省字段用 X-No-* 约定（与 CodeBuddy 官方 CLI 一致）。
// clientIP 为本次请求的客户端 IP（按参数传递，不读共享字段——避免并发串扰）；
// PassthroughIP=false 或 clientIP 为空时不注入 IP 头。
// meta 为会话头族元数据（CN/global 同构，纯新增，不改既有头），见 injectConversationHeaders。
func (c *Client) ChatHeaders(req *http.Request, a *auth.Auth, clientIP string, meta ChatMeta) {
	c.CommonHeaders(req, a)
	// chat 流式 Accept 覆盖 CommonHeaders 的非流式默认（D6）。
	req.Header.Set("Accept", "application/json, text/event-stream")
	// 官方 OpenAI Node SDK 版本（CN 与 Global 对话请求均注入）。
	req.Header.Set("X-Stainless-Package-Version", defaultStainlessPackageVersion)
	// X-Agent-Core 仅 CN 账号注入（对齐国内版 5.13.1）；国际版 5.12.4 暂未引入，不发。
	// 与 UA/Origin/Accept-Language 同口径按 a.IsGlobal() 分流（不依赖 GlobalEnabled 开关），
	// 避免零值 Client + global 账号出现国际版 UA 却带 CN 指纹头的混搭。
	if a == nil || !a.IsGlobal() {
		req.Header.Set("X-Agent-Core", "agent-cli")
	}
	if at := a.AccessTokenValue(); at != "" {
		req.Header.Set("Authorization", "Bearer "+at)
	} else {
		req.Header.Set("X-No-Authorization", "1")
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	} else {
		req.Header.Set("X-No-User-Id", "1")
	}
	// 安全红线：绝不在 chat 请求里携带 X-Refresh-Token。
	// 企业与域头按 realm 分发：CN 走既有分支（EnterpriseID/Domain 原样透传，缺省 X-No-*）；
	// global 账号由 injectGlobalChatHeaders 统一覆写为国际客户端形态
	// （X-No-Enterprise-Id=1 声明无企业 + X-Domain=www.workbuddy.ai 声明国际版域），
	// 且不回退 X-Domain 到登录会话原值——对齐 intl 项目出站头。
	if a != nil && !a.IsGlobal() {
		if a.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
		} else {
			req.Header.Set("X-No-Enterprise-Id", "1")
		}
		if d := a.DomainValue(); d != "" {
			req.Header.Set("X-Domain", d)
		} else {
			req.Header.Set("X-No-Department-Info", "1")
		}
	} else {
		c.injectGlobalChatHeaders(req, a)
	}
	// 用量归属头：真实桌面端发 X-Agent-Purpose="conversation" + X-IDE-Name/Type/X-Product
	// 识别 client，避免上游用量统计里 client/agentPurpose 为空。来源 xiaofan6ya/converter.py。
	// 默认（ClientName 空）保持 X-Product="SaaS" 兼容现状，不设 X-IDE-*（不突变归因）；
	// 配 ClientName（如 "WorkBuddy"）则四头跟随该值，对齐官方桌面端。
	c.injectAttribution(req, a)
	// 客户端 IP 透传：仅当 PassthroughIP=true 且本次请求 clientIP 参数非空（见 handler 设置）。
	// 缺省 false（反代安全边界：不把内网/代理 IP 暴露给上游）。
	c.injectClientIP(req, clientIP)
	// 设备风控头：按号推送 > 按号目录 > auth 每号 > 全局推送 > config 全局 > 文件兜底。
	c.injectDeviceToken(req, a)
	// 5.13.x+ 身份头族（X-Auth-Method / X-Userinfo）。
	c.injectIdentityHeaders(req, a)
	// 会话头族（对话/请求/消息/B3 链路）：纯新增，CN/global 同构，见 injectConversationHeaders。
	c.injectConversationHeaders(req, meta)
}

// injectConversationHeaders 注入官方客户端会话头族（issue #35 后台聚合）。
// 头族分四层，各司其职：
//   - X-Conversation-ID：会话级，多轮稳定（body 的 conversationId）。空则不发——
//     透传客户端原值优先，客户端没给就不伪造，避免误导后台建错会话。
//   - X-Conversation-Request-ID：**对话轮级聚合主键**，必发。一次 user send 内的
//     所有 tool call/重试/换号/降级复用同一个 → 后台按它聚合成一条（不再碎片化）。
//   - X-Conversation-Message-ID = X-Request-ID：消息级，每条独立（32 位 hex）。
//   - X-Root-Request-ID：= conversationRequestID（根请求追踪）。
//   - X-Trace-ID：入站透传或 = conversationRequestID。
//   - X-B3-TraceId / X-B3-SpanId / X-B3-Sampled：链路族。B3 规范只认 16/32 hex
//     TraceId 与 16 hex SpanId；入站 conversationRequestID 非法时 TraceId 回落
//     messageID（恒 32 hex），SpanId 取 messageID[:16]（每消息新）。
func (c *Client) injectConversationHeaders(req *http.Request, meta ChatMeta) {
	convReqID := meta.ConversationRequestID
	if convReqID == "" {
		// 零值 meta（直接调 ChatHeaders 的调用方/测试）也要保证聚合主键必发：
		// 本级补一个 32 hex，调用方（handler）已生成稳定的不走到这里。
		convReqID = session.NewMessageID()
	}
	messageID := session.NewMessageID()
	// 会话 ID 必须**始终发送**：国际端点收紧通道校验后，缺 X-Conversation-ID 的
	// 请求会直接 400 / 11128（conversation id missing）。入站没带时生成 32 位 hex
	// 作为本次请求的回退值（同一次出站的所有头族复用同一个，不跨请求复用）。
	convID := meta.ConversationID
	if convID == "" {
		convID = session.NewMessageID()
	}
	req.Header.Set("X-Conversation-ID", convID)
	req.Header.Set("X-Conversation-Request-ID", convReqID)
	req.Header.Set("X-Conversation-Message-ID", messageID)
	req.Header.Set("X-Request-ID", messageID)
	req.Header.Set("X-Root-Request-ID", convReqID)
	traceID := meta.TraceID
	if traceID == "" {
		traceID = convReqID
	}
	req.Header.Set("X-Trace-ID", traceID)
	b3Trace := convReqID
	if !validTraceID(b3Trace) {
		b3Trace = messageID // 非法 B3 TraceId → 回落恒 32 hex 的消息级 ID
	}
	req.Header.Set("X-B3-TraceId", b3Trace)
	req.Header.Set("X-B3-SpanId", messageID[:16])
	req.Header.Set("X-B3-Sampled", "1")
}

// validTraceID 判断 B3 TraceId 是否合法：16 或 32 位 hex（全新大小写均可）。
// 官方客户端生成的 conversationRequestId 是 32 位 hex（UUID 去横线），入站透传值
// 可能是任意形状（含横线/超长/非 hex），直接塞进 B3 头会破坏链路关联（issue #35）。
func validTraceID(s string) bool {
	if len(s) != 16 && len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// injectAttribution 注入用量归属头（X-Agent-Purpose / X-IDE-* / X-Product）。
// 仅在 chat/completions 路径生效（ChatHeaders 调用）。ClientName 非空时全量跟随该值，
// 空则只保留 X-Product="SaaS"（旧行为，向后兼容）。
//
// B 段对齐官方白名单头组（application-manifest.js:27590-27601）：X-IDE-* 四头齐全且
// 取值跟随 ClientName（X-IDE-Name/Type/Product = WorkBuddy），X-IDE-Version = 客户端
// 版本段（按域取 CN 5.13.1 / global 5.12.4，config client_version 可覆盖）。
// 与官方 banner 头组完全同形。
func (c *Client) injectAttribution(req *http.Request, a *auth.Auth) {
	// 优先级（2026-10-21 上游收紧渠道校验后重排）：
	//   ① identity 预设（显式选择 wb / vscode / cli）；
	//   ② client_name 显式覆盖（历史配置项，用户自己填的品牌）；
	//   ③ **默认 = 与默认 UA 自洽的 WB 形态**。
	//
	// ③ 为什么必须自洽：默认 UA 已经是 `WorkBuddy/5.13.1 …`（自称桌面端），
	// 而旧默认头组只发 `X-Product: SaaS` 且不发任何 X-IDE-* ⇒ "UA 说自己是
	// WorkBuddy 桌面端、头却说自己是 SaaS、且没有 IDE 标识"这种**混搭形态**
	// 正是上游 11128 渠道校验的可疑触发点。默认改成全套 WorkBuddy 后，
	// 未配置任何身份相关键的部署也发得出**同一个官方客户端**的完整形态。
	// X-Private-Data（「数据私有」声明）：与身份无关，按官方默认或运维声明注入。
	// 官方证据见 identity.go 的 privateDataValue 注释；空串 = 该身份不发此头。
	if v := c.privateDataValue(a); v != "" {
		req.Header.Set("X-Private-Data", v)
	}
	if preset, ok := c.identityPresetFor(); ok {
		c.applyIdentityPreset(req, preset, a)
		return
	}
	if c != nil && c.ClientName != "" {
		req.Header.Set("X-Agent-Purpose", "conversation")
		req.Header.Set("X-IDE-Name", c.ClientName)
		req.Header.Set("X-IDE-Type", c.ClientName)
		req.Header.Set("X-IDE-Version", c.clientVersionFor(a))
		req.Header.Set("X-Product", c.ClientName)
		return
	}
	c.applyIdentityPreset(req, identityPresets[IdentityWB], a)
}

// applyIdentityPreset 写入一套自洽的身份头。
//
// X-IDE-Version：预设未显式给出时，跟随客户端的版本段（wb / cli 预设），
// 与官方头组的形状一致（X-IDE-Version == UA 里的版本号）；版本段按账号域取
// （CN 5.13.1 / global 5.12.4，见 clientVersionFor）。
func (c *Client) applyIdentityPreset(req *http.Request, preset identityPreset, a *auth.Auth) {
	for k, v := range preset.headers {
		req.Header.Set(k, v)
	}
	if preset.headers["X-IDE-Version"] == "" && req.Header.Get("X-IDE-Name") != "" {
		req.Header.Set("X-IDE-Version", c.clientVersionFor(a))
	}
}

// injectClientIP 在 PassthroughIP 开启时把 clientIP 参数透传给上游。
// 三个等价头（X-Forwarded-For/X-Real-IP/X-Client-IP）一并设，与桌面端透传一致。
// 按**参数传递**而非读共享字段：避免并发请求交叉污染对方 IP（issue：ClientIP 竞态）。
func (c *Client) injectClientIP(req *http.Request, clientIP string) {
	if c == nil || !c.PassthroughIP || clientIP == "" {
		return
	}
	req.Header.Set("X-Forwarded-For", clientIP)
	req.Header.Set("X-Real-IP", clientIP)
	req.Header.Set("X-Client-IP", clientIP)
}

// ExtractClientIP 从入站请求提取客户端 IP 首段（X-Forwarded-For 首段，回落 X-Real-IP）。
// 供 handler 在 PassthroughIP 开启时按请求取值后传入 ChatStream（chat 路径专属，不跨请求）。
// 取不到返回空串（handler 据此跳过透传）。
func ExtractClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		for i := 0; i < len(xff); i++ {
			// 取逗号前首段并 trim 空白。
			if xff[i] == ',' {
				return strings.TrimSpace(xff[:i])
			}
		}
		return strings.TrimSpace(xff)
	}
	if real := strings.TrimSpace(r.Header.Get("X-Real-IP")); real != "" {
		return real
	}
	return ""
}

// BillingHeaders billing 接口请求头。
// UA 语义（A 段对齐官方白名单头组，application-manifest.js:27590-27601）：
//  1. 显式配置 c.UserAgent 优先（用户自定义值，全路径生效）；
//  2. 未配但 client_name 非空 → 单段 `WorkBuddy/<clientVersion>`（官方 banner/check-in
//     显式覆写 UA 的形态，不带 CLI 段）；
//  3. 两者皆空 → 保持现状不设置（Go 客户端自带默认 UA）。
func (c *Client) BillingHeaders(req *http.Request, a *auth.Auth) {
	req.Header.Set("Authorization", "Bearer "+a.AccessTokenValue())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	c.injectCodeBuddyRequest(req)
	// Accept-Language 按 realm 切（D5）：billing 域未走 CommonHeaders，单独注入。
	req.Header.Set("Accept-Language", acceptLanguageFor(a))
	if c != nil && c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	} else if ua := c.billingUAFor(a); ua != "" {
		req.Header.Set("User-Agent", ua)
	}
	if a.UID != "" {
		req.Header.Set("X-User-Id", a.UID)
	}
	if a != nil && a.IsGlobal() {
		req.Header.Set("X-No-Enterprise-Id", "1")
		req.Header.Set("X-Domain", c.globalBillingDomain(a))
	} else {
		if a.EnterpriseID != "" {
			req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
			req.Header.Set("X-Tenant-Id", a.EnterpriseID)
		}
		if d := a.DomainValue(); d != "" {
			req.Header.Set("X-Domain", d)
		}
	}
	// 设备风控头：billing 域（report/travel/balance/checkin）同样注入（见 resolveDeviceToken）。
	c.injectDeviceToken(req, a)
}

// RefreshHeaders refresh 端点专属头（X-Refresh-Token 只允许出现在这里）。
func (c *Client) RefreshHeaders(req *http.Request, a *auth.Auth) {
	c.CommonHeaders(req, a)
	req.Header.Set("X-Refresh-Token", a.RefreshTokenValue())
	if a.EnterpriseID != "" {
		req.Header.Set("X-Enterprise-Id", a.EnterpriseID)
	}
	// X-Auth-Refresh-Source 对齐官方客户端 refresh 渠道标识 "plugin"（D3）。
	req.Header.Set("X-Auth-Refresh-Source", "plugin")
}
