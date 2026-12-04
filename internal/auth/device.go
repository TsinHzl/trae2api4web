// device.go 设备号形态约束。
//
// 上游签到接口（checkin_credits/claim）校验 X-Device-Id 的**值格式**：
// 真实客户端是 15~16 位纯数字（抓包实测值如 1711320556112436）。
// 历史上 login.sh/login.go 用 openssl rand -hex 16 生成的 hex32 在风控
// 眼里不是设备号，claim 恒被拒为 9074「当前参与用户太多」（文案误导，
// 实为格式拒绝；2026-10-25 实测：hex32 8 连重试全 9074，16 位纯数字
// 3/3 立即 code:0）。status 接口不校验格式，所以额度页一切正常、
// 唯独签到从没成功过。
// 参考：CARVIN94/dsh-router-traework（同源项目，含抓包证据与迁移逻辑）。
package auth

import (
	"crypto/rand"
	"math/big"
)

// IsRealDeviceID 报告 id 是否为真实客户端设备号形态（15~16 位纯数字）。
// hex32 / UUID / 空串均返回 false。
func IsRealDeviceID(id string) bool {
	if len(id) < 15 || len(id) > 16 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

// NewDeviceID 生成 16 位纯数字设备号。
//
// 首位取 1-9（为 0 则实际 15 位），后 15 位逐位均匀取 0-9。
// 逐位均匀是为了避免 `10^15 + rand` 式写法把高位钉死、批量号共享
// 可识别前缀，等于主动给风控递「同一生成器批发」的特征。
func NewDeviceID() string {
	digit := func(max int) byte {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(max)))
		if err != nil {
			// crypto/rand 失败不可恢复（极端环境），退化到可预测值也优于 panic
			return '0'
		}
		return byte('0' + n.Int64())
	}
	out := make([]byte, 16)
	out[0] = digit(9) + 1 // 1-9
	for i := 1; i < 16; i++ {
		out[i] = digit(10)
	}
	return string(out)
}

// NormalizeDeviceID 把非法形态的设备号换成新生成的 16 位数字；
// 合法则原样返回。changed 报告是否发生替换（调用方据此决定落盘）。
// 判重维度是账号而非设备（实测换新 id 后 checked_in 状态保留），
// 存量 hex32 账号换号不会重复签到。
func NormalizeDeviceID(id string) (newID string, changed bool) {
	if IsRealDeviceID(id) {
		return id, false
	}
	return NewDeviceID(), true
}
