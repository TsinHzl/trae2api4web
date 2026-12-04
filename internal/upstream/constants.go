// constants.go SOLO 上游技术常量（SPEC §1，来自实测，禁止改动）。
package upstream

const (
	AgentHost      = "https://trae-api-cn.mchost.guru"
	UgHost         = "https://api.trae.cn"
	OAuthHost      = "https://api.trae.com.cn"
	ConsoleHost    = "https://www.trae.cn"
	ClientID       = "en1oxy7wnw8j9n" // SOLO stable
	AppID          = "6eefa01c-1036-4c7e-9ca5-d891f63bfcd8"
	IdeVersion     = "0.1.52"
	IdeVersionCode = "20260811"
	DeviceBrand    = "83DG"
	OSVersion      = "Windows 11 Pro"
	Function       = "solo_work_lite"

	// 端点
	EpChat          = "/api/agent/v3/llm_utils_chat"
	EpModels        = "/api/ide/v1/get_detail_param"
	EpExchange      = "/cloudide/api/v3/trae/oauth/ExchangeToken"
	EpUserInfo      = "/cloudide/api/v3/trae/GetUserInfo"
	EpCheckinStatus = "/trae/api/v2/ug/checkin_credits/status"
	EpCheckinClaim  = "/trae/api/v2/ug/checkin_credits/claim"
	// 活动/权益领取（2026-10-25 本仓库真号实测可用；语义参照
	// misakano7545/traework2api-panel 对多真号的实测，仅 api.trae.cn 存在）。
	EpActivityInfo   = "/trae/api/v2/ug/activity/info"
	EpActivityAction = "/trae/api/v2/ug/activity/action"
	EpGrantBenefit   = "/trae/api/v2/pay/grant_work_benefit"
	EpFissionGrant   = "/trae/api/v2/ug/work_fission/grant"
	// EpCodeFissionGrant 邀请裂变奖励的专用端点。上游按 activity_id 分端点：
	// code_fission_* 只认 code_fission/grant、work_fission_* 只认 work_fission/grant，
	// 打错端点一律回 9090「活动暂不可用」（2026-11-03 真号对照实测）。
	EpCodeFissionGrant = "/trae/api/v2/ug/code_fission/grant"
	EpEntUsage         = "/trae/api/v2/pay/ide_user_ent_usage"
)
