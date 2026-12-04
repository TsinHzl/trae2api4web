package upstream

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"trae2api-web/internal/auth"
)

// TestClaimActivitiesRoutes 活动领取的两条链路与「领不到不是失败」的判定。
// 钉住四件会静默出错的事：103 裂变必须带 activity_id 单独领；其余走
// activity/action；grant_work_benefit 是兜底总入口（body 形状固定）；
// 9069/9090/9070 是「现在领不到」而不是错误（记成错误会让面板每天报错）。
// 语义移植自 misakano7545/traework2api-panel（2026-10-19 对真号实测）。
func TestClaimActivitiesRoutes(t *testing.T) {
	var paths, bodies []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, string(b))
		switch r.URL.Path {
		case EpActivityInfo:
			// 四条：一条 103 进行中、一条 103 已过期、一条 105、一条 103 但 Enabled=false
			return jsonResp(200, `{"commercial_activities":[
				{"activity_id":"fission_live","activity_type":103,"Enabled":true,"start_time_ms":1,"end_time_ms":99999999999999},
				{"activity_id":"fission_dead","activity_type":103,"Enabled":true,"start_time_ms":1,"end_time_ms":2},
				{"activity_id":"checkin_x","activity_type":105,"Enabled":true},
				{"activity_id":"fission_off","activity_type":103,"Enabled":false}]}`), nil
		case EpFissionGrant:
			return jsonResp(200, `{"code":0}`), nil
		case EpActivityAction:
			// 券类活动：action 是唯一回 work_extra 的接口（granted/prize_text）
			return jsonResp(200, `{"work_extra":{"grantable":false,"granted":true,"prize_text":"测试券"}}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069,"message":"活动暂不可用"}`), nil
		}
		t.Fatalf("意外的上游路径 %s", r.URL.Path)
		return nil, nil
	})

	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("9069 是「现在领不到」，不该报错：%v", err)
	}
	if !claimed {
		t.Error("有活动领取成功，claimed 应为 true")
	}
	// 只打四条：清单 + 一条裂变（另一条过期、一条 Enabled=false）+ 一条 action + 权益兜底
	// （action 直接回了 granted=true，无需复查）
	if len(paths) != 4 {
		t.Fatalf("应只请求 4 次（清单 + 1 条裂变 + 1 条 action + 权益），实得 %v", paths)
	}
	if !strings.Contains(bodies[1], `"activity_id":"fission_live"`) {
		t.Errorf("裂变领取必须带 activity_id，实得 %s", bodies[1])
	}
	if !strings.Contains(bodies[2], `"activity_id":"checkin_x"`) {
		t.Errorf("action 也要带 activity_id，实得 %s", bodies[2])
	}
	if !strings.Contains(bodies[3], `"trae_client":"Lite"`) || !strings.Contains(bodies[3], `"device_id":"`) {
		t.Errorf("权益领取的 body 形状不对：%s", bodies[3])
	}
	// 每条活动都要有结论（含上游给的 prize_text）：panel 靠 notes 逐条展示，
	// 只回「暂无可领」时用户分不清是没得领还是被拒。
	if len(notes) != 3 || !strings.Contains(notes[0], "fission_live") || !strings.Contains(notes[1], "测试券") {
		t.Errorf("notes 应含 fission_live、带券名的 action、权益兜底各一条，实得 %v", notes)
	}
	if !strings.Contains(notes[2], "权益包") || !strings.Contains(notes[2], "暂不可用") {
		t.Errorf("权益兜底 9069 应写明暂不可用，实得 %s", notes[2])
	}
}

// TestClaimActivitiesPendingCodesAreNotErrors 各链路的 pending 码（9069/9090/9070）
// 都不是失败：ClaimActivities 应返回 nil error（下一轮自然会再试）。
func TestClaimActivitiesPendingCodesAreNotErrors(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[]}`), nil
		case EpActivityAction, EpFissionGrant:
			return jsonResp(200, `{"code":9070,"message":"暂无领取权限"}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9090,"message":"活动暂不可用"}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("pending 码不是错误：%v", err)
	}
	if claimed {
		t.Error("全部 pending 时 claimed 应为 false")
	}
	// 清单为空，只有权益兜底一条：pending 也要写明「暂不可用」，否则面板无法解释。
	if len(notes) != 1 || !strings.Contains(notes[0], "暂不可用") {
		t.Errorf("notes 应含权益兜底一条且注明暂不可用，实得 %v", notes)
	}
}

// TestClaimActivitiesRealCodeError 非 pending 的非 0 业务码是真实失败，必须报错带 code。
func TestClaimActivitiesRealCodeError(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[{"activity_id":"x","activity_type":105,"Enabled":true}]}`), nil
		case EpActivityAction:
			return jsonResp(200, `{"code":9074,"message":"当前参与用户太多"}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":0}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, _, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err == nil || !strings.Contains(err.Error(), "9074") {
		t.Fatalf("真实业务码失败要报错带 code，实得 notes=%v err=%v", notes, err)
	}
}

// TestClaimActivitiesEmptyBodyRechecks action 受理但回 {}（本仓库真号实测
// student_auth_reward 如此）：到账与否只能看复查的 granted 翻转，不能不报结论。
func TestClaimActivitiesEmptyBodyRechecks(t *testing.T) {
	infoCalls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			infoCalls++
			if infoCalls == 1 {
				return jsonResp(200, `{"commercial_activities":[{"activity_id":"student_auth_reward","activity_type":107,"Enabled":true,"work_extra":{"grantable":true,"granted":false}}]}`), nil
			}
			// 复查：granted 已翻转
			return jsonResp(200, `{"commercial_activities":[{"activity_id":"student_auth_reward","activity_type":107,"Enabled":true,"work_extra":{"grantable":false,"granted":true}}]}`), nil
		case EpActivityAction:
			return jsonResp(200, `{}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069,"message":"活动暂不可用"}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("9069 与空 body 都不该报错：%v", err)
	}
	if !claimed {
		t.Errorf("复查 granted 翻转后 claimed 应为 true，notes=%v", notes)
	}
	if infoCalls != 2 {
		t.Errorf("空 body 必须触发一次复查（info 应请求 2 次），实得 %d", infoCalls)
	}
	if !strings.Contains(strings.Join(notes, "|"), "student_auth_reward：已领取") {
		t.Errorf("复查到账要写已领取，实得 %v", notes)
	}
}

// TestClaimActivitiesEmptyBodyNotGranted 复查仍无 granted：如实报「上游未发放」，
// 不能报成已领取，也不能报成失败。
func TestClaimActivitiesEmptyBodyNotGranted(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[{"activity_id":"student_auth_reward","activity_type":107,"Enabled":true,"work_extra":{"grantable":true,"granted":false}}]}`), nil
		case EpActivityAction:
			return jsonResp(200, `{}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069,"message":"活动暂不可用"}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if claimed {
		t.Error("复查未翻转时 claimed 必须为 false")
	}
	if !strings.Contains(strings.Join(notes, "|"), "上游未发放") {
		t.Errorf("需要如实说明未发放，实得 %v", notes)
	}
}

// TestClaimActivitiesFissionEndpointPerID 裂变端点按 activity_id 前缀分叉：
// code_fission_* 只认 code_fission/grant，打 work_fission/grant 恒 9090。
func TestClaimActivitiesFissionEndpointPerID(t *testing.T) {
	var paths []string
	c := testClient(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[
				{"activity_id":"code_fission_202609","activity_type":103,"Enabled":true},
				{"activity_id":"work_fission_202607","activity_type":103,"Enabled":true}]}`), nil
		case EpCodeFissionGrant, EpFissionGrant:
			return jsonResp(200, `{"code":9070,"message":"暂无可领取权益"}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069,"message":"活动暂不可用"}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	if _, _, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"}); err != nil {
		t.Fatalf("9070 不是失败：%v", err)
	}
	var codePath, workPath []string
	for _, p := range paths {
		switch p {
		case EpCodeFissionGrant:
			codePath = append(codePath, p)
		case EpFissionGrant:
			workPath = append(workPath, p)
		}
	}
	if len(codePath) != 1 || len(workPath) != 1 {
		t.Fatalf("两个裂变活动应各打各自端点各一次，实得 %v", paths)
	}
}

// TestClaimActivitiesSkipsCheckinType 104 归签到链路，不该打 activity/action
// （上游对它恒回 9090，混进来只会多一条假失败）。
func TestClaimActivitiesSkipsCheckinType(t *testing.T) {
	var sawAction bool
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[{"activity_id":"checkin_credits","activity_type":104,"Enabled":true}]}`), nil
		case EpActivityAction:
			sawAction = true
			return jsonResp(200, `{"code":9090}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, _, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if sawAction {
		t.Error("104 不应打 activity/action")
	}
	for _, n := range notes {
		if strings.Contains(n, "checkin_credits") {
			t.Errorf("104 不该出现在 notes，实得 %v", notes)
		}
	}
}

// TestClaimActivitiesAlreadyGranted 领取前 granted=true：直接给结论，不重复打写请求。
func TestClaimActivitiesAlreadyGranted(t *testing.T) {
	var actionCalls int
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"commercial_activities":[{"activity_id":"student_auth_reward","activity_type":107,"Enabled":true,"work_extra":{"grantable":false,"granted":true}}]}`), nil
		case EpActivityAction:
			actionCalls++
			return jsonResp(200, `{}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err != nil {
		t.Fatalf("不该报错：%v", err)
	}
	if actionCalls != 0 {
		t.Errorf("已领过的活动不该再打写接口，实得 %d 次", actionCalls)
	}
	if claimed {
		t.Error("本次没有新领取，claimed 应为 false")
	}
	if !strings.Contains(strings.Join(notes, "|"), "此前已领取") {
		t.Errorf("notes=%v", notes)
	}
}

// TestWorkExtraStringBooleans 上游可能把布尔下发成 "true"/"false" 字符串，
// 纯 bool 会让整条响应解析失败，把已领取误报成解析错误。
func TestWorkExtraStringBooleans(t *testing.T) {
	var we workExtra
	raw := `{"grantable":"false","granted":"true","auto_grant":"true","prize_text":"券"}`
	if err := json.Unmarshal([]byte(raw), &we); err != nil {
		t.Fatalf("字符串布尔不该导致解析失败：%v", err)
	}
	if !bool(we.Granted) || bool(we.Grantable) || !bool(we.AutoGrant) {
		t.Errorf("we=%+v", we)
	}
	if we.PrizeText != "券" {
		t.Errorf("prize_text=%q", we.PrizeText)
	}
}

// TestClaimActivitiesActivityListBusinessCode activity/info 回非 0 业务码时
// 必须作为错误上报，不能当成「空清单」：后者会让复查把已受理的活动
// 误判成「上游未发放」。兜底入口仍要尝试。
func TestClaimActivitiesActivityListBusinessCode(t *testing.T) {
	var benefitCalls int
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			return jsonResp(200, `{"code":9074,"message":"当前参与用户太多"}`), nil
		case EpGrantBenefit:
			benefitCalls++
			return jsonResp(200, `{"code":9069,"message":"活动暂不可用"}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err == nil || !strings.Contains(err.Error(), "9074") {
		t.Fatalf("清单业务码失败要报错带 code，实得 notes=%v err=%v", notes, err)
	}
	if claimed {
		t.Error("清单失败时不该声称领取成功")
	}
	if benefitCalls != 1 {
		t.Errorf("清单失败仍要尝试兜底入口，实得 %d 次", benefitCalls)
	}
}

// TestClaimActivitiesRecheckBusinessCode 复查返回业务码失败时，必须说明
// 「已受理但无法确认到账」，不能报成「上游未发放」。
func TestClaimActivitiesRecheckBusinessCode(t *testing.T) {
	infoCalls := 0
	c := testClient(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case EpActivityInfo:
			infoCalls++
			if infoCalls == 1 {
				return jsonResp(200, `{"commercial_activities":[{"activity_id":"student_auth_reward","activity_type":107,"Enabled":true,"work_extra":{"grantable":true,"granted":false}}]}`), nil
			}
			return jsonResp(200, `{"code":9074,"message":"忙"}`), nil
		case EpActivityAction:
			return jsonResp(200, `{}`), nil
		case EpGrantBenefit:
			return jsonResp(200, `{"code":9069}`), nil
		}
		return jsonResp(200, `{}`), nil
	})
	notes, claimed, err := c.ClaimActivities(&auth.Auth{AccessToken: "at"})
	if err == nil {
		t.Fatalf("复查失败要上报错误，notes=%v", notes)
	}
	if claimed {
		t.Error("无法确认到账时不该声称已领取")
	}
	joined := strings.Join(notes, "|")
	if !strings.Contains(joined, "复查失败") {
		t.Errorf("需写明复查失败，实得 %v", notes)
	}
	if strings.Contains(joined, "上游未发放") {
		t.Errorf("业务码失败不能说成未发放，实得 %v", notes)
	}
}
