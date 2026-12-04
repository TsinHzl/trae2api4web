package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"trae2api-web/internal/auth"
	"trae2api-web/internal/pool"
	"trae2api-web/internal/upstream"
)

// claimFake 按路径分派权益领取相关接口：activity/info、activity/action、
// work_fission/grant、grant_work_benefit、ide_user_ent_usage。
type claimFake struct {
	t            *testing.T // 断言用：请求 context 里取不到 *testing.T，必须显式注入
	infoBody     string
	actionBody   string
	fissionBody  string
	grantBody    string
	entBody      string
	actionCalls  int
	grantCalls   int
	entCalls     int
	actionStatus int // 0 表示 200
	grantStatus  int
}

func newClaimUpstream(f *claimFake) *upstream.Client {
	return &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			status, body := http.StatusOK, ""
			switch {
			case strings.HasSuffix(r.URL.Path, "/activity/info"):
				status, body = http.StatusOK, f.infoBody
			case strings.HasSuffix(r.URL.Path, "/activity/action"):
				f.actionCalls++
				if f.actionStatus != 0 {
					status = f.actionStatus
				}
				body = f.actionBody
			case strings.HasSuffix(r.URL.Path, "/work_fission/grant"):
				if !strings.Contains(string(b), `"activity_id"`) {
					f.t.Errorf("fission grant must carry activity_id: %s", b)
				}
				status, body = http.StatusOK, f.fissionBody
			case strings.HasSuffix(r.URL.Path, "/grant_work_benefit"):
				f.grantCalls++
				if f.grantStatus != 0 {
					status = f.grantStatus
				}
				body = f.grantBody
			case strings.HasSuffix(r.URL.Path, "/ide_user_ent_usage"):
				f.entCalls++
				body = checkinEntBody
				if f.entBody != "" {
					body = f.entBody
				}
			}
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
			}, nil
		})},
		AgentHost: "https://fake.example",
		UgHost:    "https://fake.example",
		OAuthHost: "https://fake.example",
		ClientID:  upstream.ClientID,
	}
}

func newClaimHandler(t *testing.T, f *claimFake) (*Handler, *pool.Pool) {
	f.t = t
	p := testPoolWith(&auth.Auth{UID: "u1", AccessToken: "at1", ExpiresAt: 9999999999, DeviceID: "1711320556112436"})
	return newAdminTestHandler(Config{Pool: p, Upstream: newClaimUpstream(f)}), p
}

func postClaim(h *Handler) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withTestSession(httptest.NewRequest("POST", "/admin/api/accounts/u1/benefits/claim", nil)))
	return rec
}

// TestAdminClaimBenefitsSuccess 全链路成功：notes 透传 + EntUsage 刷新额度 + 解冻。
func TestAdminClaimBenefitsSuccess(t *testing.T) {
	f := &claimFake{
		infoBody:    `{"commercial_activities":[{"activity_id":"fission_live","activity_type":103,"Enabled":true}]}`,
		fissionBody: `{"code":0}`,
		actionBody:  `{"work_extra":{"granted":true,"prize_text":"测试券"}}`,
		grantBody:   `{"code":0}`,
	}
	h, p := newClaimHandler(t, f)
	p.Cooldown("u1", pool.CoolSoft, 3600e9, "test")
	rec := postClaim(h)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var resp struct {
		Claimed bool     `json:"claimed"`
		Notes   []string `json:"notes"`
		Remain  int64    `json:"remain"`
		Packs   int      `json:"packs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Claimed || len(resp.Notes) != 2 || resp.Remain != 900 || resp.Packs != 1 {
		t.Errorf("resp=%+v", resp)
	}
	if st, ok := p.Status("u1"); ok && st.Cooling {
		t.Errorf("still cooling after credits refreshed: %+v", st)
	}
}

// TestAdminClaimBenefitsNothingToClaim 全部 pending（现在领不到）：不算失败，claimed=false。
func TestAdminClaimBenefitsNothingToClaim(t *testing.T) {
	f := &claimFake{
		infoBody:  `{"commercial_activities":[]}`,
		grantBody: `{"code":9069,"message":"活动暂不可用"}`,
	}
	h, _ := newClaimHandler(t, f)
	rec := postClaim(h)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"claimed":false`) {
		t.Errorf("body=%s", rec.Body)
	}
	if !strings.Contains(rec.Body.String(), `"remain"`) {
		t.Errorf("额度照常刷新: %s", rec.Body)
	}
}

// TestAdminClaimBenefitsBusinessError 非 pending 业务码 → 502 claim_failed，且不泄露上游原文。
func TestAdminClaimBenefitsBusinessError(t *testing.T) {
	f := &claimFake{
		infoBody:   `{"commercial_activities":[{"activity_id":"x","activity_type":105,"Enabled":true}]}`,
		actionBody: `{"code":9074,"message":"当前参与用户太多"}`,
		grantBody:  `{"code":0}`,
	}
	h, _ := newClaimHandler(t, f)
	rec := postClaim(h)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "claim_failed") {
		t.Errorf("body=%s", rec.Body)
	}
	if strings.Contains(rec.Body.String(), "当前参与用户太多") {
		t.Errorf("upstream detail leaked: %s", rec.Body)
	}
}

// TestAdminClaimBenefitsPartialSuccessCarriesNotes 部分成功部分失败时，502 响应
// 也要带 notes——否则已到账的权益被整体失败掩盖，用户会反复重试。
func TestAdminClaimBenefitsPartialSuccessCarriesNotes(t *testing.T) {
	f := &claimFake{
		infoBody:    `{"commercial_activities":[{"activity_id":"ok_one","activity_type":103,"Enabled":true}]}`,
		fissionBody: `{"code":0}`,
		grantBody:   `{"code":9074,"message":"当前参与用户太多"}`,
	}
	h, _ := newClaimHandler(t, f)
	rec := postClaim(h)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "ok_one：已领取") {
		t.Errorf("502 should carry successful notes: %s", rec.Body)
	}
}

// TestAdminClaimBenefitsNoAuth 无会话 → 401。
func TestAdminClaimBenefitsNoAuth(t *testing.T) {
	h := newAdminTestHandler(Config{Pool: pool.New(""), Upstream: upstream.New()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/admin/api/accounts/u1/benefits/claim", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("code=%d want 401 body=%s", rec.Code, rec.Body)
	}
}
