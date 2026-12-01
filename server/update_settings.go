package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	pgdb "github.com/jishengkele/naxia/db"
	"github.com/jishengkele/naxia/selfupdate"
)

const updateSettingsKey = "update.network"

type updateSettings struct {
	Proxy string `json:"proxy"`
}

func (cfg *updateSettings) validate() error {
	cfg.Proxy = strings.TrimSpace(cfg.Proxy)
	if _, err := selfupdate.ParseProxy(cfg.Proxy); err != nil {
		return err
	}
	return nil
}

func (s *Server) loadUpdateSettings() (updateSettings, error) {
	cfg := updateSettings{}
	raw, ok, err := s.m.pg.GetSetting(updateSettingsKey)
	if err != nil {
		return cfg, fmt.Errorf("读取更新网络设置失败: %w", err)
	}
	if ok {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return cfg, fmt.Errorf("更新网络设置格式无效")
		}
	}
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (s *Server) getUpdateSettings(w http.ResponseWriter, r *http.Request) {
	cfg, err := s.loadUpdateSettings()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, cfg)
}

func (s *Server) putUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var cfg updateSettings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&cfg); err != nil {
		writeErr(w, 400, "更新网络设置格式无效")
		return
	}
	if err := cfg.validate(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := s.m.pg.SetSettingContext(r.Context(), updateSettingsKey, string(raw)); err != nil {
		writeErr(w, 500, "保存更新网络设置失败")
		return
	}
	s.m.applyEgressPolicy() // 更新代理变了，强制代理白名单里的条目要跟着换
	writeJSON(w, 200, cfg)
}

// Capture one effective proxy for both release discovery and all asset downloads.
// A different proxy bypasses cached success/error results from the previous route.
func (s *Server) updateClient() (*http.Client, string, error) {
	cfg, err := s.loadUpdateSettings()
	if err != nil {
		return nil, "", err
	}
	proxy := strings.TrimSpace(cfg.Proxy)
	// 强制全局代理下，出站只放行落地代理/数据库/LLM/DNS，GitHub 不在白名单里，
	// 于是"检查更新"会直接 connection refused。两条出路：给 GitHub 开口子（等于
	// 让本机 IP 直连 GitHub），或者让更新请求也走落地代理。选后者：语义一致，
	// 也不牺牲本机 IP 的隐蔽性。显式配置了「更新代理」时仍以它为准。
	// 多落地：更新走 update 用途，可单独指向一条带宽充足的落地。
	if proxy == "" && s.m != nil && s.m.ForceProxyOnly() {
		proxy = strings.TrimSpace(s.m.EffectiveProxy(pgdb.PurposeUpdate))
	}
	client, err := selfupdate.NewClient(proxy)
	return client, proxy, err
}
