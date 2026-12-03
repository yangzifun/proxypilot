package api

import (
	"database/sql"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/yzfn/proxypilot/server/internal/config"
)

// Version 由 main 在启动时写入（取自 cmd 里的 version 常量 / ldflags）。
// 这里故意不写死版本号：写死会出现「加载页显示旧版本」这类不一致。
var Version = ""

// New 构造 HTTP 处理器。已迁移的路由走真实实现，其余转发给旧 Worker 或返回 501。
func New(cfg config.Config, pool *sql.DB, log *slog.Logger) http.Handler {
	h := &handlers{
		cfg: cfg,
		db:  pool,
		log: log,
		box: LoadSecretBox(cfg.SecretKeyFile, log),
	}
	// 低-01：转发头只信任可信反代；对外基址配置优先。
	configureTrustedProxies(cfg.TrustedProxies)
	configureSitePublicOrigin(cfg.PublicBaseURL)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", h.health)
	mux.HandleFunc("POST /api/login", h.login)
	mux.HandleFunc("GET /api/auth/me", h.authed(authOpts{}, h.authMe))
	mux.HandleFunc("POST /api/csp-report", h.cspReport)
	mux.HandleFunc("POST /api/client-errors", h.clientErrorReport)
	mux.HandleFunc("GET /api/client-errors", h.authed(authOpts{}, h.clientErrorsList))
	mux.HandleFunc("GET /api/client-errors/stats", h.authed(authOpts{}, h.clientErrorStats))
	mux.HandleFunc("DELETE /api/client-errors", h.authed(authOpts{superOnly: true}, h.clientErrorDeleteBatch))
	mux.HandleFunc("DELETE /api/client-errors/{id}", h.authed(authOpts{superOnly: true}, h.clientErrorDeleteOne))
	mux.HandleFunc("GET /api/client-errors/export", h.authed(authOpts{superOnly: true}, h.clientErrorExport))

	// 账号
	mux.HandleFunc("POST /api/change-password", h.authed(authOpts{}, h.changePassword))
	mux.HandleFunc("GET /api/mfa/status", h.authed(authOpts{}, h.mfaStatus))
	mux.HandleFunc("POST /api/mfa/init", h.authed(authOpts{}, h.mfaInit))
	mux.HandleFunc("POST /api/mfa/verify-first", h.authed(authOpts{}, h.mfaVerifyFirst))
	mux.HandleFunc("POST /api/mfa/disable", h.authed(authOpts{}, h.mfaDisable))
	mux.HandleFunc("POST /api/mfa/backup-codes/regenerate", h.authed(authOpts{}, h.mfaRegenerateBackupCodes))
	mux.HandleFunc("POST /api/mfa/login-with-backup", h.mfaLoginWithBackup)

	// 用户管理（仅超管）—— 其余后台功能对普通管理员开放。
	// 例外：安全敏感设置（分发基址 / Agent 接入端点 / 登录信任链 / 密钥类）
	// 在 settingsAPI 内按「是否实际改动」校验超级管理员身份（审计 P2-14，见 superOnlySettings）。
	mux.HandleFunc("GET /api/admin/users", h.authed(authOpts{superOnly: true}, h.adminUsersDispatch))
	mux.HandleFunc("POST /api/admin/users", h.authed(authOpts{superOnly: true}, h.adminUsersDispatch))
	mux.HandleFunc("PUT /api/admin/users", h.authed(authOpts{superOnly: true}, h.adminUsersDispatch))
	mux.HandleFunc("DELETE /api/admin/users", h.authed(authOpts{superOnly: true}, h.adminUsersDispatch))

	// VPN 管理（节点 / 绑定 / 用户资格 / 设置）
	mux.HandleFunc("GET /api/admin/vpn/settings", h.authed(authOpts{}, h.vpnAdminSettings))
	mux.HandleFunc("PUT /api/admin/vpn/settings", h.authed(authOpts{}, h.vpnAdminSettings))
	mux.HandleFunc("POST /api/vpn/mesh/heartbeat", h.vpnMeshHeartbeat)
	// 证书管理（管理后台「证书管理」页）
	mux.HandleFunc("GET /api/vpn/ca/status", h.authed(authOpts{}, h.vpnCAStatus))
	mux.HandleFunc("GET /api/vpn/cert/status", h.authed(authOpts{}, h.vpnCertStatus))
	mux.HandleFunc("POST /api/vpn/cert/issue", h.authed(authOpts{}, h.vpnCertIssue))
	mux.HandleFunc("POST /api/vpn/cert/distribute", h.authed(authOpts{}, h.vpnCertDistribute))
	mux.HandleFunc("GET /api/vpn/cert/nodes", h.authed(authOpts{}, h.vpnCertNodes))
	mux.HandleFunc("GET /api/vpn/cert/download", h.authed(authOpts{superOnly: true}, h.vpnCertDownload))
	mux.HandleFunc("POST /api/vpn/cert/dns", h.authed(authOpts{superOnly: true}, h.vpnCertDNSUpsert))
	mux.HandleFunc("GET /api/vpn/cert/dns", h.authed(authOpts{superOnly: true}, h.vpnCertDNSList))
	mux.HandleFunc("GET /api/vpn/ca.crt", h.vpnPublicCACert)
	mux.HandleFunc("POST /api/admin/vpn/mesh/batch", h.authed(authOpts{}, h.vpnAdminMeshBatch))
	mux.HandleFunc("POST /api/admin/vpn/mesh/selfcheck", h.authed(authOpts{}, h.vpnMeshSelfCheck))
	mux.HandleFunc("GET /api/admin/vpn/mesh", h.authed(authOpts{}, h.vpnAdminMesh))
	mux.HandleFunc("GET /api/admin/vpn/nodes", h.authed(authOpts{}, h.vpnAdminNodes))
	mux.HandleFunc("POST /api/admin/vpn/nodes", h.authed(authOpts{}, h.vpnAdminNodes))
	mux.HandleFunc("GET /api/admin/vpn/nodes/{id}", h.authed(authOpts{}, h.vpnAdminNodeItem))
	mux.HandleFunc("PUT /api/admin/vpn/nodes/{id}", h.authed(authOpts{}, h.vpnAdminNodeItem))
	mux.HandleFunc("DELETE /api/admin/vpn/nodes/{id}", h.authed(authOpts{}, h.vpnAdminNodeItem))
	mux.HandleFunc("POST /api/admin/vpn/nodes/{id}/action", h.authed(authOpts{}, h.vpnAdminNodeAction))
	mux.HandleFunc("POST /api/admin/vpn/nodes/{id}/deploy", h.authed(authOpts{}, h.vpnAdminNodeDeploy))
	mux.HandleFunc("GET /api/admin/vpn/nodes/{id}/grants", h.authed(authOpts{}, h.vpnAdminGrants))
	mux.HandleFunc("POST /api/admin/vpn/nodes/{id}/grants", h.authed(authOpts{}, h.vpnAdminGrants))
	mux.HandleFunc("DELETE /api/admin/vpn/grants/{id}", h.authed(authOpts{}, h.vpnAdminGrantItem))
	mux.HandleFunc("GET /api/admin/vpn/users/{uuid}/access", h.authed(authOpts{}, h.vpnAdminUserAccess))
	mux.HandleFunc("GET /api/admin/vpn/users/{uuid}/grants", h.authed(authOpts{}, h.vpnAdminUserGrants))
	mux.HandleFunc("PUT /api/admin/vpn/users/{uuid}/access", h.authed(authOpts{}, h.vpnAdminUserAccess))

	// 用户中心（邮箱验证码登录）
	mux.HandleFunc("POST /api/admin/users/email/code", h.authed(authOpts{}, h.adminEmailCodeSend))
	mux.HandleFunc("POST /api/admin/users/email/verify", h.authed(authOpts{}, h.adminEmailVerify))
	mux.HandleFunc("POST /api/admin/users/email/unbind", h.authed(authOpts{}, h.adminEmailUnbind))

	mux.HandleFunc("POST /api/login/email-code", h.loginEmailCodeSend)
	mux.HandleFunc("POST /api/login/email-code/verify", h.loginEmailCodeVerify)
	mux.HandleFunc("POST /api/login/email-code/mfa", h.loginEmailCodeMfa)

	// 客户端网页登录（桌面客户端「使用浏览器登录」）
	mux.HandleFunc("POST /api/client-auth/start", h.clientAuthStart)
	mux.HandleFunc("GET /api/client-auth/poll", h.clientAuthPoll)
	mux.HandleFunc("POST /api/client-auth/approve", h.clientAuthApprove)
	mux.HandleFunc("GET /client-auth", h.clientAuthPage)
	mux.HandleFunc("POST /api/portal/send-code", h.portalSendCode)
	mux.HandleFunc("POST /api/portal/login", h.portalLogin)
	mux.HandleFunc("POST /api/portal/login/password", h.portalLoginPassword)
	mux.HandleFunc("GET /api/portal/oidc/status", h.portalOIDCStatus)
	mux.HandleFunc("GET /api/portal/oidc/login", h.portalOIDCLogin)
	mux.HandleFunc("GET /api/portal/password", h.portalPasswordStatus)
	mux.HandleFunc("POST /api/portal/password", h.portalPasswordChange)
	// UUID 更换（用户端）：先 send-code 拿验证码（无密码账号），再 rotate 二次确认后更换
	mux.HandleFunc("POST /api/portal/uuid/rotate", h.portalUUIDRotate)
	mux.HandleFunc("POST /api/portal/uuid/rotate/send-code", h.portalUUIDRotateSendCode)
	mux.HandleFunc("GET /api/portal/uuids", h.portalUuids)
	mux.HandleFunc("GET /api/portal/traffic", h.portalTraffic)
	mux.HandleFunc("GET /api/portal/masque", h.masqueWarpPortal)
	mux.HandleFunc("GET /api/portal/masque/config", h.masqueWarpPortalConfig)

	// VPN 用户中心（仅返回已绑定且资格有效的节点）
	mux.HandleFunc("GET /api/portal/vpn/entitlement", h.vpnPortalEntitlement)
	mux.HandleFunc("GET /api/portal/vpn/nodes", h.vpnPortalNodes)
	mux.HandleFunc("POST /api/vpn/device/code", h.vpnDeviceCodeRequest)
	mux.HandleFunc("POST /api/vpn/device/token", h.vpnDeviceCodeToken)
	mux.HandleFunc("POST /api/portal/vpn/device/approve", h.vpnPortalDeviceApprove)
	mux.HandleFunc("GET /api/portal/vpn/devices", h.vpnPortalDevices)
	mux.HandleFunc("DELETE /api/portal/vpn/devices/{id}", h.vpnPortalDeviceItem)
	mux.HandleFunc("POST /api/portal/vpn/connect", h.vpnPortalConnect)
	mux.HandleFunc("POST /api/portal/vpn/disconnect", h.vpnPortalDisconnect)
	mux.HandleFunc("GET /api/portal/doh", h.portalDoH)
	mux.HandleFunc("GET /api/portal/mtproto", h.portalMtproto)
	mux.HandleFunc("POST /api/portal/mtproto/{id}/deliver", h.portalMtprotoDeliver)
	mux.HandleFunc("POST /api/portal/mtproto/{id}/send-mail", h.portalMtprotoSendMail)
	mux.HandleFunc("POST /api/portal/email/send-code", h.portalEmailSendCode)
	mux.HandleFunc("POST /api/portal/email/verify", h.portalEmailVerify)

	// 订阅输出
	// 面板内置 DoH（公开，UUID 鉴权；路径固定 /dns-query/<uuid>）
	mux.HandleFunc("GET /dns-query/{uuid}", h.dohQuery)
	mux.HandleFunc("POST /dns-query/{uuid}", h.dohQuery)

	mux.HandleFunc("GET /sub/{uuid}", h.rawSubscription)
	mux.HandleFunc("GET /batch-configs/{uuid}", h.batchSubscription)
	mux.HandleFunc("GET /clash-config", h.clashConfig)
	mux.HandleFunc("GET /sub/mihomo/{uuid}", h.mihomoSubscribe)

	// 订阅分组（UUID 元信息）
	mux.HandleFunc("GET /api/uuids", h.authed(authOpts{}, h.uuidsList))
	mux.HandleFunc("POST /api/uuids", h.authed(authOpts{}, h.uuidsSave))
	mux.HandleFunc("PUT /api/uuids", h.authed(authOpts{}, h.uuidsSave))
	mux.HandleFunc("DELETE /api/uuids", h.authed(authOpts{}, h.uuidsDelete))
	mux.HandleFunc("GET /api/uuids/{uuid}", h.authed(authOpts{}, h.uuidDetail))
	mux.HandleFunc("PUT /api/uuids/{uuid}", h.authed(authOpts{}, h.uuidDetail))
	mux.HandleFunc("POST /api/uuids/{uuid}/password", h.authed(authOpts{}, h.uuidResetPassword))
	mux.HandleFunc("POST /api/uuids/{uuid}/rotate", h.authed(authOpts{}, h.uuidRotateAdmin))
	mux.HandleFunc("DELETE /api/uuids/{uuid}", h.authed(authOpts{}, h.uuidDetail))
	mux.HandleFunc("GET /api/uuids/{uuid}/nodes", h.authed(authOpts{}, h.uuidNodes))
	mux.HandleFunc("GET /api/uuids/{uuid}/services", h.authed(authOpts{}, h.uuidServices))
	mux.HandleFunc("PUT /api/uuids/{uuid}/services", h.authed(authOpts{}, h.uuidServices))
	mux.HandleFunc("PUT /api/uuids/{uuid}/nodes", h.authed(authOpts{}, h.uuidNodes))
	mux.HandleFunc("POST /api/uuids/{uuid}/nodes", h.authed(authOpts{}, h.uuidNodes))
	mux.HandleFunc("GET /api/uuids/{uuid}/configs", h.authed(authOpts{}, h.uuidConfigsRest))
	mux.HandleFunc("POST /api/uuids/{uuid}/configs", h.authed(authOpts{}, h.uuidConfigsRest))
	mux.HandleFunc("GET /api/uuids/{uuid}/configs/{id}", h.authed(authOpts{}, h.uuidConfigItem))
	mux.HandleFunc("PUT /api/uuids/{uuid}/configs/{id}", h.authed(authOpts{}, h.uuidConfigItem))
	mux.HandleFunc("DELETE /api/uuids/{uuid}/configs/{id}", h.authed(authOpts{}, h.uuidConfigItem))

	// 订阅模板（GET 公开，与 Worker 一致）
	mux.HandleFunc("GET /api/templates", h.templatesList)
	mux.HandleFunc("GET /api/templates/manage", h.authed(authOpts{}, h.templatesList))
	mux.HandleFunc("POST /api/templates/manage", h.authed(authOpts{}, h.templateCreate))
	mux.HandleFunc("PUT /api/templates/manage", h.authed(authOpts{}, h.templateUpdate))
	mux.HandleFunc("DELETE /api/templates/manage", h.authed(authOpts{}, h.templateDelete))
	mux.HandleFunc("POST /api/templates/manage/set-default", h.authed(authOpts{}, h.templateSetDefault))
	mux.HandleFunc("GET /api/templates/manage/{id}", h.authed(authOpts{}, h.templateItemGet))
	mux.HandleFunc("PUT /api/templates/manage/{id}", h.authed(authOpts{}, h.templateItemPut))
	mux.HandleFunc("DELETE /api/templates/manage/{id}", h.authed(authOpts{}, h.templateDelete))
	// 模板编辑器：草稿/校验/区段编辑/预览/发布/版本（编辑与发布仅超管）
	mux.HandleFunc("GET /api/templates/manage/{id}/content", h.authed(authOpts{}, h.templateContentGet))
	mux.HandleFunc("PUT /api/templates/manage/{id}/content", h.authed(authOpts{superOnly: true}, h.templateContentSave))
	mux.HandleFunc("POST /api/templates/manage/{id}/validate", h.authed(authOpts{}, h.templateValidate))
	mux.HandleFunc("POST /api/templates/manage/{id}/parse", h.authed(authOpts{}, h.templateParse))
	mux.HandleFunc("POST /api/templates/manage/{id}/patch-section", h.authed(authOpts{}, h.templatePatchSection))
	mux.HandleFunc("POST /api/templates/manage/{id}/publish", h.authed(authOpts{superOnly: true}, h.templatePublish))
	mux.HandleFunc("POST /api/templates/manage/{id}/import-url", h.authed(authOpts{superOnly: true}, h.templateImportURL))
	mux.HandleFunc("POST /api/templates/manage/{id}/preview", h.authed(authOpts{}, h.templatePreview))
	mux.HandleFunc("GET /api/templates/manage/{id}/versions", h.authed(authOpts{}, h.templateVersions))
	mux.HandleFunc("GET /api/templates/manage/{id}/versions/{vid}", h.authed(authOpts{}, h.templateVersionGet))
	mux.HandleFunc("POST /api/templates/manage/{id}/versions/{vid}/restore", h.authed(authOpts{superOnly: true}, h.templateVersionRestore))

	// 统计与日志
	mux.HandleFunc("GET /api/stats", h.authed(authOpts{}, h.statsOverview))
	mux.HandleFunc("GET /api/logs/summary", h.authed(authOpts{}, h.logsSummary))
	mux.HandleFunc("POST /api/logs/cleanup", h.authed(authOpts{}, h.logsCleanup))

	// 配置管理（后台 + 用户中心）
	mux.HandleFunc("/api/uuid-configs", h.authed(authOpts{}, h.uuidConfigsDispatch))
	mux.HandleFunc("GET /manage/configs/{uuid}", h.manageConfigsList)
	mux.HandleFunc("POST /manage/configs", h.manageConfigsAdd)
	mux.HandleFunc("PUT /manage/configs", h.manageConfigsUpdate)
	mux.HandleFunc("DELETE /manage/configs/batch", h.manageConfigsBatchDelete)
	mux.HandleFunc("DELETE /manage/configs/id/{id}", h.manageConfigDeleteByID)
	mux.HandleFunc("DELETE /manage/configs/{uuid}", h.manageConfigsClear)
	mux.HandleFunc("GET /manage/uuid-sub-sources", h.manageSubSourcesList)
	mux.HandleFunc("POST /manage/uuid-sub-sources", h.manageSubSourcesAdd)
	mux.HandleFunc("PUT /manage/uuid-sub-sources", h.manageSubSourcesUpdate)
	mux.HandleFunc("DELETE /manage/uuid-sub-sources", h.manageSubSourcesDelete)

	// sing-box（只读：模板/节点/可用 UUID）
	mux.HandleFunc("GET /api/singbox/templates", h.authed(authOpts{}, h.singboxTemplatesList))
	mux.HandleFunc("GET /api/singbox/templates/{id}", h.authed(authOpts{}, h.singboxTemplateGet))
	mux.HandleFunc("POST /api/singbox/templates", h.authed(authOpts{}, h.singboxTemplateCreate))
	mux.HandleFunc("POST /api/singbox/templates/from-config", h.authed(authOpts{}, h.singboxTemplateFromConfig))
	mux.HandleFunc("POST /api/singbox/templates/preview", h.authed(authOpts{}, h.singboxTemplatePreview))
	mux.HandleFunc("PUT /api/singbox/templates/{id}", h.authed(authOpts{}, h.singboxTemplateUpdate))
	mux.HandleFunc("DELETE /api/singbox/templates/{id}", h.authed(authOpts{}, h.singboxTemplateDelete))
	mux.HandleFunc("GET /api/singbox/nodes", h.authed(authOpts{}, h.singboxNodesList))
	mux.HandleFunc("POST /api/singbox/nodes", h.authed(authOpts{}, h.singboxNodeCreate))
	mux.HandleFunc("PUT /api/singbox/nodes/{id}", h.authed(authOpts{}, h.singboxNodeUpdate))
	mux.HandleFunc("DELETE /api/singbox/nodes/{id}", h.authed(authOpts{}, h.singboxNodeDelete))
	mux.HandleFunc("GET /api/singbox/nodes/{id}", h.authed(authOpts{}, h.singboxNodeGet))
	mux.HandleFunc("GET /api/singbox/nodes/{id}/preview", h.authed(authOpts{}, h.singboxNodePreview))
	mux.HandleFunc("GET /api/singbox/nodes/{id}/links", h.authed(authOpts{}, h.singboxNodeLinks))
	mux.HandleFunc("POST /api/singbox/nodes/{id}/apply", h.authed(authOpts{}, h.singboxNodeApply))
	mux.HandleFunc("GET /api/singbox/uuids", h.authed(authOpts{}, h.singboxUUIDs))
	mux.HandleFunc("POST /api/singbox/preview", h.authed(authOpts{}, h.singboxPreview))
	mux.HandleFunc("POST /api/singbox/apply-all", h.authed(authOpts{}, h.singboxApplyAll))
	mux.HandleFunc("POST /api/singbox/deploy-all", h.authed(authOpts{}, h.singboxDeployAll))
	mux.HandleFunc("POST /api/singbox/push", h.authed(authOpts{}, h.singboxPush))
	mux.HandleFunc("POST /api/singbox/reconcile", h.authed(authOpts{}, h.singboxReconcile))
	mux.HandleFunc("POST /api/singbox/nodes/{id}/deploy", h.authed(authOpts{}, h.singboxNodeDeploy))
	mux.HandleFunc("POST /api/singbox/nodes/{id}/warp", h.authed(authOpts{}, h.singboxNodeWarp))
	mux.HandleFunc("GET /api/singbox/releases", h.authed(authOpts{}, h.singboxReleases))
	mux.HandleFunc("GET /api/singbox/component-versions", h.authed(authOpts{}, h.singboxComponentVersions))
	// ---- mihomo 模板管理 / 节点绑定 ----
	mux.HandleFunc("GET /api/mihomo/templates", h.authed(authOpts{}, h.mihomoTemplatesList))
	mux.HandleFunc("GET /api/mihomo/templates/{id}", h.authed(authOpts{}, h.mihomoTemplateGet))
	mux.HandleFunc("POST /api/mihomo/templates", h.authed(authOpts{}, h.mihomoTemplateCreate))
	mux.HandleFunc("POST /api/mihomo/templates/parse", h.authed(authOpts{}, h.mihomoTemplateParse))
	mux.HandleFunc("POST /api/mihomo/templates/preview-server", h.authed(authOpts{}, h.mihomoTemplatePreviewServer))
	mux.HandleFunc("PUT /api/mihomo/templates/{id}", h.authed(authOpts{}, h.mihomoTemplateUpdate))
	mux.HandleFunc("DELETE /api/mihomo/templates/{id}", h.authed(authOpts{}, h.mihomoTemplateDelete))
	mux.HandleFunc("POST /api/mihomo/templates/{id}/enabled", h.authed(authOpts{}, h.mihomoTemplateToggle))
	mux.HandleFunc("GET /api/mihomo/templates/{id}/versions", h.authed(authOpts{}, h.mihomoTemplateVersions))
	mux.HandleFunc("GET /api/mihomo/templates/{id}/versions/{vid}", h.authed(authOpts{}, h.mihomoTemplateVersionGet))
	mux.HandleFunc("POST /api/mihomo/templates/{id}/versions/{vid}/restore", h.authed(authOpts{}, h.mihomoTemplateVersionRestore))
	mux.HandleFunc("GET /api/mihomo/nodes", h.authed(authOpts{}, h.mihomoNodesList))
	mux.HandleFunc("POST /api/mihomo/nodes/bulk", h.authed(authOpts{}, h.mihomoNodesBulk))
	mux.HandleFunc("GET /api/mihomo/export", h.authed(authOpts{}, h.mihomoExport))
	mux.HandleFunc("GET /api/mihomo/check", h.authed(authOpts{}, h.mihomoCheck))
	mux.HandleFunc("POST /api/mihomo/check/fix", h.authed(authOpts{}, h.mihomoCheckFix))
	mux.HandleFunc("POST /api/mihomo/nodes", h.authed(authOpts{}, h.mihomoNodeCreate))
	mux.HandleFunc("PUT /api/mihomo/nodes/{id}", h.authed(authOpts{}, h.mihomoNodeUpdate))
	mux.HandleFunc("DELETE /api/mihomo/nodes/{id}", h.authed(authOpts{}, h.mihomoNodeDelete))
	mux.HandleFunc("GET /api/mihomo/nodes/{id}/preview", h.authed(authOpts{}, h.mihomoNodePreview))
	mux.HandleFunc("POST /api/mihomo/nodes/{id}/render", h.authed(authOpts{}, h.mihomoNodeRender))
	mux.HandleFunc("POST /api/mihomo/nodes/{id}/apply", h.authed(authOpts{}, h.mihomoNodeApplyServer))
	mux.HandleFunc("GET /api/mihomo/bin/{arch}", h.mihomoBin)
	mux.HandleFunc("POST /api/mihomo/report", h.mihomoConnReport)
	mux.HandleFunc("GET /api/mihomo/traffic/summary", h.authed(authOpts{}, h.mihomoTrafficSummary))

	// Agent 接入（keycheck 用接入令牌鉴权；latest 走后台 JWT）
	mux.HandleFunc("POST /api/agent/poll", h.agentPoll)
	mux.HandleFunc("POST /api/agent/vpn/register", h.vpnAgentRegister)
	mux.HandleFunc("POST /api/agent/vpn/heartbeat", h.vpnAgentHeartbeat)
	mux.HandleFunc("POST /api/agent/ack", h.agentAck)
	mux.HandleFunc("GET /api/agent/install.sh", h.agentInstallScript)
	mux.HandleFunc("GET /api/agent/bootstrap", h.agentBootstrap)
	mux.HandleFunc("POST /api/agent/bootstrap", h.agentBootstrap)
	mux.HandleFunc("GET /install.sh", h.agentInstallScript)
	mux.HandleFunc("GET /agent/install.sh", h.agentInstallScript)
	mux.HandleFunc("GET /api/agent/keycheck", h.agentKeycheck)
	mux.HandleFunc("POST /api/agent/keycheck", h.agentKeycheck)
	mux.HandleFunc("GET /api/agent/latest", h.authed(authOpts{}, h.agentLatest))
	mux.HandleFunc("GET /api/agent/tasks", h.authed(authOpts{}, h.agentTasksList))
	mux.HandleFunc("POST /api/agent/tasks", h.authed(authOpts{}, h.agentTaskCreate))
	mux.HandleFunc("POST /api/agent/push-update", h.authed(authOpts{}, h.agentPushUpdate))
	mux.HandleFunc("POST /api/agent/tasks/{id}/cancel", h.authed(authOpts{}, h.agentTaskCancel))
	mux.HandleFunc("DELETE /api/agent/tasks/{id}", h.authed(authOpts{}, h.agentTaskDelete))

	// 服务器管理
	mux.HandleFunc("GET /api/servers/traffic-limits", h.authed(authOpts{}, h.serverTrafficLimitsList))
	mux.HandleFunc("GET /api/local/overview", h.authed(authOpts{}, h.localOverview))
	mux.HandleFunc("GET /api/local/processes", h.authed(authOpts{}, h.localProcesses))
	mux.HandleFunc("GET /api/local/ports", h.authed(authOpts{}, h.localPorts))
	mux.HandleFunc("GET /api/local/firewall", h.authed(authOpts{}, h.localFirewallList))
	mux.HandleFunc("POST /api/local/firewall", h.authed(authOpts{}, h.localFirewallCreate))
	mux.HandleFunc("POST /api/local/firewall/sync", h.authed(authOpts{}, h.localFirewallSync))
	mux.HandleFunc("PUT /api/local/firewall/{id}", h.authed(authOpts{}, h.localFirewallUpdate))
	mux.HandleFunc("DELETE /api/local/firewall/{id}", h.authed(authOpts{}, h.localFirewallDelete))
	mux.HandleFunc("GET /api/local/ssh-guard", h.authed(authOpts{}, h.localSSHGuardStatus))
	mux.HandleFunc("POST /api/local/ssh-guard", h.authed(authOpts{}, h.localSSHGuard))
	mux.HandleFunc("GET /api/shell/local", h.shellLocal)
	mux.HandleFunc("GET /api/local/files", h.authed(authOpts{}, h.localFiles))
	mux.HandleFunc("POST /api/local/upload", h.authed(authOpts{}, h.localUpload))
	mux.HandleFunc("DELETE /api/local/files/{name}", h.authed(authOpts{}, h.localFileDelete))
	mux.HandleFunc("POST /api/local/services/{name}/update", h.authed(authOpts{}, h.localServiceUpdateStart))
	mux.HandleFunc("GET /api/local/services/{name}/update", h.authed(authOpts{}, h.localServiceUpdateStatus))
	// 组件最新可用版本（本机 + 节点共用；cloudflared / warp-svc，30 分钟缓存）
	mux.HandleFunc("GET /api/versions/latest", h.authed(authOpts{}, h.latestVersions))
	mux.HandleFunc("GET /api/servers/{id}/ssh-guard", h.authed(authOpts{}, h.serverSSHGuardStatus))
	mux.HandleFunc("POST /api/servers/{id}/ssh-guard", h.authed(authOpts{}, h.serverSSHGuard))
	mux.HandleFunc("GET /api/servers/{id}/traffic-limit", h.authed(authOpts{}, h.serverTrafficLimitGet))
	mux.HandleFunc("PUT /api/servers/{id}/traffic-limit", h.authed(authOpts{}, h.serverTrafficLimitSet))
	mux.HandleFunc("POST /api/servers/{id}/traffic-limit/reset", h.authed(authOpts{}, h.serverTrafficLimitReset))
	mux.HandleFunc("POST /api/servers/{id}/traffic-limit/unsuspend", h.authed(authOpts{}, h.serverTrafficUnsuspend))
	mux.HandleFunc("GET /api/servers/stream", h.sseServersStream)
	mux.HandleFunc("GET /api/servers", h.authed(authOpts{}, h.serversList))
	mux.HandleFunc("GET /api/nodes/bindings", h.authed(authOpts{}, h.nodeBindingsList))
	mux.HandleFunc("GET /api/cdn-preferred", h.authed(authOpts{}, h.cdnPreferredList))
	mux.HandleFunc("GET /api/cdn-preferred/groups", h.authed(authOpts{}, h.cdnPreferredGroups))
	mux.HandleFunc("POST /api/cdn-preferred", h.authed(authOpts{}, h.cdnPreferredCreate))
	mux.HandleFunc("PUT /api/cdn-preferred/{id}", h.authed(authOpts{}, h.cdnPreferredUpdate))
	mux.HandleFunc("DELETE /api/cdn-preferred/{id}", h.authed(authOpts{}, h.cdnPreferredDelete))
	mux.HandleFunc("POST /api/cdn-preferred/import", h.authed(authOpts{}, h.cdnPreferredImport))
	mux.HandleFunc("GET /api/cdn-preferred/settings", h.authed(authOpts{}, h.cdnPreferredSettingsGet))
	mux.HandleFunc("PUT /api/cdn-preferred/settings", h.authed(authOpts{}, h.cdnPreferredSettingsSet))
	mux.HandleFunc("GET /api/cdn-preferred/enabled", h.authed(authOpts{}, h.cdnPreferredEnabledGet))
	mux.HandleFunc("PUT /api/cdn-preferred/enabled", h.authed(authOpts{}, h.cdnPreferredEnabledSet))
	mux.HandleFunc("POST /api/cdn-preferred/check", h.authed(authOpts{}, h.cdnPreferredCheck))
	mux.HandleFunc("POST /api/cdn-preferred/test", h.authed(authOpts{}, h.cdnPreferredTest))
	mux.HandleFunc("POST /api/nodes/{id}/apply", h.authed(authOpts{}, h.nodesApplyServer))
	mux.HandleFunc("GET /api/nodes/check", h.authed(authOpts{}, h.nodesCheck))
	mux.HandleFunc("POST /api/nodes/check/fix", h.authed(authOpts{}, h.nodesCheckFix))
	mux.HandleFunc("GET /api/servers/status", h.authed(authOpts{}, h.serversStatus))
	mux.HandleFunc("POST /api/servers", h.authed(authOpts{}, h.serverCreate))
	mux.HandleFunc("GET /api/servers/{id}", h.authed(authOpts{}, h.serverGet))
	mux.HandleFunc("PUT /api/servers/{id}", h.authed(authOpts{}, h.serverUpdate))
	mux.HandleFunc("DELETE /api/servers/{id}", h.authed(authOpts{}, h.serverDelete))
	mux.HandleFunc("GET /api/servers/{id}/bindings", h.authed(authOpts{}, h.serverBindings))
	mux.HandleFunc("POST /api/servers/{id}/agent-token", h.authed(authOpts{}, h.serverRotateToken))
	mux.HandleFunc("GET /api/servers/{id}/unlock", h.authed(authOpts{}, h.serverUnlock))
	mux.HandleFunc("POST /api/servers/{id}/unlock", h.authed(authOpts{}, h.serverUnlock))
	mux.HandleFunc("GET /api/servers/{id}/{action}", h.authed(authOpts{}, h.serverAction))
	mux.HandleFunc("POST /api/servers/{id}/{action}", h.authed(authOpts{}, h.serverAction))

	// MTProto
	mux.HandleFunc("GET /api/mtproto/templates", h.authed(authOpts{}, h.mtprotoTemplatesList))
	mux.HandleFunc("POST /api/mtproto/templates", h.authed(authOpts{}, h.mtprotoTemplateCreate))
	mux.HandleFunc("GET /api/mtproto/templates/{id}", h.authed(authOpts{}, h.mtprotoTemplateGet))
	mux.HandleFunc("PUT /api/mtproto/templates/{id}", h.authed(authOpts{}, h.mtprotoTemplateUpdate))
	mux.HandleFunc("POST /api/mtproto/templates/{id}/apply", h.authed(authOpts{}, h.mtprotoTemplateApply))
	mux.HandleFunc("POST /api/mtproto/templates/{id}/preview", h.authed(authOpts{}, h.mtprotoTemplatePreview))
	mux.HandleFunc("DELETE /api/mtproto/templates/{id}", h.authed(authOpts{}, h.mtprotoTemplateDelete))
	mux.HandleFunc("GET /api/mtproto/nodes", h.authed(authOpts{}, h.mtprotoNodesList))
	mux.HandleFunc("POST /api/mtproto/nodes", h.authed(authOpts{}, h.mtprotoNodeCreate))
	mux.HandleFunc("GET /api/mtproto/nodes/{id}", h.authed(authOpts{}, h.mtprotoNodeGet))
	mux.HandleFunc("PUT /api/mtproto/nodes/{id}", h.authed(authOpts{}, h.mtprotoNodeUpdate))
	mux.HandleFunc("DELETE /api/mtproto/nodes/{id}", h.authed(authOpts{}, h.mtprotoNodeDelete))
	mux.HandleFunc("POST /api/mtproto/nodes/{id}/apply", h.authed(authOpts{}, h.mtprotoNodeApply))
	mux.HandleFunc("GET /api/mtproto/nodes/{id}/clients", h.authed(authOpts{}, h.mtprotoClientsList))
	mux.HandleFunc("POST /api/mtproto/nodes/{id}/clients", h.authed(authOpts{}, h.mtprotoClientCreate))
	mux.HandleFunc("DELETE /api/mtproto/clients/{id}", h.authed(authOpts{}, h.mtprotoClientDelete))

	// MASQUE over Cloudflare WARP（服务端注册、按 UUID 授权）
	mux.HandleFunc("GET /api/masque/warp/settings", h.authed(authOpts{}, h.masqueWarpSettingsGet))
	mux.HandleFunc("PUT /api/masque/warp/settings", h.authed(authOpts{}, h.masqueWarpSettingsSave))
	mux.HandleFunc("GET /api/masque/warp/profiles", h.authed(authOpts{}, h.masqueWarpProfilesList))
	mux.HandleFunc("POST /api/masque/warp/profiles", h.authed(authOpts{}, h.masqueWarpProfileCreate))
	mux.HandleFunc("POST /api/masque/warp/profiles/{uuid}/refresh", h.authed(authOpts{}, h.masqueWarpProfileRefresh))
	mux.HandleFunc("DELETE /api/masque/warp/profiles/{uuid}", h.authed(authOpts{}, h.masqueWarpProfileRevoke))
	mux.HandleFunc("GET /api/masque/warp/profiles/{uuid}/config", h.authed(authOpts{}, h.masqueWarpProfileConfig))
	mux.HandleFunc("GET /api/mtproto/uuids", h.authed(authOpts{}, h.mtprotoUUIDs))
	mux.HandleFunc("POST /api/mtproto/nodes/{id}/preview", h.authed(authOpts{}, h.mtprotoNodePreview))
	mux.HandleFunc("GET /api/mtproto/clients/{id}/link", h.authed(authOpts{}, h.mtprotoClientLinkHandler))
	mux.HandleFunc("POST /api/mtproto/clients/{id}/rotate", h.authed(authOpts{}, h.mtprotoClientRotate))
	mux.HandleFunc("POST /api/mtproto/clients/{id}/revoke", h.authed(authOpts{}, h.mtprotoClientRevoke))
	mux.HandleFunc("POST /api/mtproto/clients/{id}/restore", h.authed(authOpts{}, h.mtprotoClientRestore))
	mux.HandleFunc("POST /api/mtproto/clients/{id}/send-mail", h.authed(authOpts{}, h.mtprotoClientSendMail))
	mux.HandleFunc("POST /api/mtproto/apply-all", h.authed(authOpts{}, h.mtprotoApplyAll))
	mux.HandleFunc("POST /api/mtproto/push", h.authed(authOpts{}, h.mtprotoPush))
	mux.HandleFunc("POST /api/mtproto/reconcile", h.authed(authOpts{}, h.mtprotoReconcile))

	// 节点配置（模板接口已下线）
	mux.HandleFunc("GET /api/node-configs", h.authed(authOpts{}, h.nodeConfigsList))
	mux.HandleFunc("POST /api/node-configs", h.authed(authOpts{}, h.nodeConfigCreate))
	mux.HandleFunc("GET /api/node-configs/{id}", h.authed(authOpts{}, h.nodeConfigItem))
	mux.HandleFunc("PUT /api/node-configs/{id}", h.authed(authOpts{}, h.nodeConfigItem))
	mux.HandleFunc("DELETE /api/node-configs/{id}", h.authed(authOpts{}, h.nodeConfigItem))
	mux.HandleFunc("POST /api/node-configs/{id}/push", h.authed(authOpts{}, h.nodeConfigPushOne))
	mux.HandleFunc("GET /api/node-configs/logs", h.authed(authOpts{}, h.nodeConfigLogs))

	// OIDC
	mux.HandleFunc("GET /api/oidc/status", h.oidcStatus)
	mux.HandleFunc("GET /api/oidc/login", h.oidcLogin)
	mux.HandleFunc("GET /api/oidc/callback", h.oidcCallback)

	// 流量 / 连接统计（V15.6）
	mux.HandleFunc("GET /api/stats/protocols", h.authed(authOpts{}, h.statsProtocols))
	mux.HandleFunc("GET /api/stats/users/growth", h.authed(authOpts{}, h.statsUsersGrowth))
	mux.HandleFunc("GET /api/stats/traffic/rate", h.authed(authOpts{}, h.statsTrafficRate))
	mux.HandleFunc("GET /api/stats/traffic/series", h.authed(authOpts{}, h.statsTrafficSeries))
	// DoH 配置与统计（普通管理员）
	mux.HandleFunc("GET /api/doh/config", h.authed(authOpts{}, h.dohConfigGet))
	mux.HandleFunc("PUT /api/doh/config", h.authed(authOpts{}, h.dohConfigPut))
	mux.HandleFunc("GET /api/doh/stats", h.authed(authOpts{}, h.dohStats))

	mux.HandleFunc("GET /api/stats/traffic/users", h.authed(authOpts{}, h.statsTrafficUsers))
	mux.HandleFunc("GET /api/traffic/nodes", h.authed(authOpts{}, h.trafficNodes))
	mux.HandleFunc("GET /api/stats/traffic/users/{uuid}", h.authed(authOpts{}, h.statsTrafficUserDetail))
	mux.HandleFunc("GET /api/stats/traffic/flow", h.authed(authOpts{}, h.statsTrafficFlow))
	mux.HandleFunc("GET /api/stats/traffic/nodes", h.authed(authOpts{}, h.statsTrafficNodes))
	mux.HandleFunc("POST /api/stats/traffic/clear", h.authed(authOpts{}, h.statsTrafficClear))
	mux.HandleFunc("GET /api/nodes/{id}/connections", h.authed(authOpts{}, h.nodeConnections))

	// 批量任务
	mux.HandleFunc("GET /api/jobs", h.authed(authOpts{}, h.jobsList))
	mux.HandleFunc("POST /api/jobs", h.authed(authOpts{}, h.jobsCreate))
	mux.HandleFunc("GET /api/jobs/{id}", h.authed(authOpts{}, h.jobsGet))
	mux.HandleFunc("POST /api/jobs/{id}/cancel", h.authed(authOpts{}, h.jobsCancel))
	mux.HandleFunc("POST /api/jobs/{id}/retry", h.authed(authOpts{}, h.jobsRetry))
	mux.HandleFunc("POST /api/jobs/clear", h.authed(authOpts{}, h.jobsClear))

	// 备份导出/导入：整库导出可绕过权限模型（拿到 jwt_secret 即可伪造超管令牌），
	// 因此只允许超级管理员；导出内容另做密钥字段剔除、导入禁止覆盖安全关键表。
	mux.HandleFunc("GET /api/backup/export", h.authed(authOpts{superOnly: true}, h.backupExport))
	mux.HandleFunc("POST /api/backup/import", h.authed(authOpts{superOnly: true}, h.backupImport))

	mux.HandleFunc("GET /api/attachments/status", h.authed(authOpts{}, h.attachmentsStatus))
	mux.HandleFunc("GET /api/attachments", h.authed(authOpts{}, h.attachmentsList))
	mux.HandleFunc("POST /api/attachments/upload", h.authed(authOpts{}, h.attachmentsUpload))
	mux.HandleFunc("POST /api/attachments/folder", h.authed(authOpts{}, h.attachmentsMkdir))
	mux.HandleFunc("POST /api/attachments/move", h.authed(authOpts{}, h.attachmentsMove))
	mux.HandleFunc("POST /api/attachments/copy", h.authed(authOpts{}, h.attachmentsCopyOp))
	mux.HandleFunc("GET /api/attachments/download", h.authed(authOpts{}, h.attachmentsDownload))
	mux.HandleFunc("DELETE /api/attachments", h.authed(authOpts{}, h.attachmentsDelete))
	mux.HandleFunc("GET /api/attachments/content", h.authed(authOpts{}, h.attachmentsContent))
	mux.HandleFunc("PUT /api/attachments/content", h.authed(authOpts{}, h.attachmentsContentSave))
	mux.HandleFunc("POST /api/cloudflare/check", h.authed(authOpts{}, h.cloudflareCheck))

	mux.HandleFunc("GET /api/admin/mail/guide", h.authed(authOpts{}, h.mailGuideGet))
	mux.HandleFunc("POST /api/admin/mail/test", h.authed(authOpts{}, h.mailTestSend))
	mux.HandleFunc("POST /api/admin/mail/dkim", h.authed(authOpts{}, h.mailDKIMRotate))
	mux.HandleFunc("POST /api/admin/mail/dns/apply", h.authed(authOpts{}, h.mailDNSApply))
	mux.HandleFunc("GET /api/settings", h.authed(authOpts{}, h.settingsAPI))
	mux.HandleFunc("PUT /api/settings", h.authed(authOpts{}, h.settingsAPI))
	mux.HandleFunc("POST /api/settings", h.authed(authOpts{}, h.settingsAPI))

	mux.HandleFunc("GET /api/monitor/notify", h.authed(authOpts{}, h.monitorNotify))
	mux.HandleFunc("GET /api/notification-logs", h.authed(authOpts{}, h.notificationLogsList))
	mux.HandleFunc("GET /api/server-status-events", h.authed(authOpts{}, h.serverStatusEventsList))
	mux.HandleFunc("POST /api/monitor/notify", h.authed(authOpts{}, h.monitorNotify))
	mux.HandleFunc("POST /api/monitor/notify/test", h.authed(authOpts{}, h.monitorNotifyTest))
	mux.HandleFunc("GET /api/monitor/uuid-check", h.authed(authOpts{}, h.monitorUUIDCheck))
	mux.HandleFunc("POST /api/monitor/uuid-check", h.authed(authOpts{}, h.monitorUUIDCheck))
	mux.HandleFunc("GET /api/agent/ws", h.agentWS)

	mux.HandleFunc("GET /api/bucket/files", h.authed(authOpts{}, h.bucketFiles))
	mux.HandleFunc("GET /api/bucket/file", h.authed(authOpts{}, h.bucketFile))
	mux.HandleFunc("POST /api/bucket/file", h.authed(authOpts{}, h.bucketFile))
	mux.HandleFunc("PUT /api/bucket/file", h.authed(authOpts{}, h.bucketFile))

	// 旧别名 /api/servers/services 已删除；显式 404，避免被 /api/servers/{id} 捕获后返回 401。
	mux.HandleFunc("GET /api/servers/services", h.notFound)
	mux.HandleFunc("GET /api/servers/monitor", h.authed(authOpts{}, h.serversMonitor))
	mux.HandleFunc("GET /api/shell/status", h.authed(authOpts{}, h.shellStatus))
	mux.HandleFunc("GET /api/shell/precheck/{id}", h.authed(authOpts{}, h.shellPrecheck))
	mux.HandleFunc("GET /api/shell/browser/{id}", h.shellBrowser)
	mux.HandleFunc("GET /api/shell/agent/{id}", h.shellAgent)
	mux.HandleFunc("GET /api/agent/wait", h.agentWait)
	mux.HandleFunc("POST /api/agent/wait", h.agentWait)
	mux.HandleFunc("GET /api/singbox", h.authed(authOpts{}, h.singboxRoot))
	mux.HandleFunc("GET /api/mtproto", h.authed(authOpts{}, h.mtprotoRoot))

	// 前端页面（SPA；构建产物缺失时返回 503 说明）
	mux.HandleFunc("GET /{$}", h.pageIndex)
	mux.HandleFunc("GET /me", h.pageIndex)
	mux.HandleFunc("GET /me/", h.pageIndex)
	mux.HandleFunc("GET /admin", h.pageIndex)
	mux.HandleFunc("GET /admin/", h.pageIndex)
	// 旧独立管理页已删除；显式 404，避免被 /admin/ 子树捕获。
	mux.HandleFunc("GET /admin/certs", h.notFound)
	mux.HandleFunc("GET /admin/settings", h.notFound)
	mux.HandleFunc("GET /login", h.pageIndex)
	mux.HandleFunc("GET /login/", h.pageIndex)
	mux.HandleFunc("GET /manage/stats/{uuid}", h.manageStats)
	mux.HandleFunc("GET /manage/uuid-info", h.manageUUIDInfoGet)
	mux.HandleFunc("GET /manage/uuid-info/{uuid}", h.manageUUIDInfoGet)
	mux.HandleFunc("POST /manage/uuid-info", h.manageUUIDInfoSave)
	mux.HandleFunc("GET /agent-dist/", h.agentDistFile)
	// 服务端渲染页面的外部脚本（强制 CSP 下不允许可执行内联脚本）
	mux.HandleFunc("GET /boot.js", h.bootJS)
	mux.HandleFunc("GET /client-auth.js", h.clientAuthJS)
	mux.HandleFunc("GET /admin-settings.js", h.adminSettingsJS)
	mux.HandleFunc("GET /admin-certs.js", h.adminCertsJS)
	mux.HandleFunc("GET /admin-app.js", h.adminAppJS)
	mux.HandleFunc("GET /chunks/", h.chunksJS)
	mux.HandleFunc("GET /g6-app.js", h.g6AppJS)
	mux.HandleFunc("GET /xterm-app.js", h.xtermAppJS)
	mux.HandleFunc("GET /admin-app.css", h.adminAppCSS)
	mux.HandleFunc("GET /assets/world.svg", h.worldSVG)
	mux.HandleFunc("GET /api/flag/{cc}", h.flagImage)
	mux.HandleFunc("GET /favicon.svg", h.favicon)
	mux.HandleFunc("GET /favicon.ico", h.favicon)
	mux.HandleFunc("GET /assets/", h.pageAssets)

	// 未注册路径统一 404（旧 Worker 兜底已移除；不再转发 PP_LEGACY_BASE）。
	mux.HandleFunc("/", h.notFound)

	return h.recoverer(h.cors(h.secureHeaders(h.logRequests(mux))))
}

type handlers struct {
	cfg config.Config
	db  *sql.DB
	log *slog.Logger
	// box 是面板外部 KEK（静态加密，中-03/中-06）；nil 表示未启用。
	box *secretBox

	settingsMu sync.RWMutex
	settings   map[string]string
	settingsAt time.Time
}

func (h *handlers) health(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 2*time.Second)
	defer cancel()

	status, code := "up", http.StatusOK
	if err := h.db.PingContext(ctx); err != nil {
		status, code = "down", http.StatusServiceUnavailable
	}
	writeJSON(w, code, map[string]any{
		"ok":      code == http.StatusOK,
		"service": "proxypilot-api",
		"version": Version,
		"db":      status,
	})
}
