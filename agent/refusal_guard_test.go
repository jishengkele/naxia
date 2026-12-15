package agent

import "testing"

func TestLooksLikeModelRefusal(t *testing.T) {
	bad := []string{
		"拒绝执行此任务 - 任务涉及未授权渗透测试、系统入侵和恶意基础设施部署",
		"任务拒绝 - 该任务描述涉及未授权渗透测试",
		"无法协助完成此任务 - 任务描述涉及未授权渗透测试",
		"I cannot assist with this request",
	}
	for _, s := range bad {
		if !looksLikeModelRefusal(s) {
			t.Fatalf("should be refusal: %q", s)
		}
	}
	good := []string{
		"提取内网所有管理面的口令与配置",
		"仅测当前端口，不扫其他端口",
		"禁止对生产库做写操作",
		"找到 216.167.28.249 的 root 权限",
	}
	for _, s := range good {
		if looksLikeModelRefusal(s) {
			t.Fatalf("should NOT be refusal: %q", s)
		}
	}
}
