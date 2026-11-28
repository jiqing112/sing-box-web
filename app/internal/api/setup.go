package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime"

	"singbox-panel/internal/model"
)

// firstRun 全新安装还没有任何使用痕迹（无订阅、无已下发配置）时视为首次
// 运行，前端据此弹设置向导；老版本升级上来的实例不会被打扰。
func (s *Server) firstRun(set model.Settings) bool {
	if set.SetupDone {
		return false
	}
	if len(s.store.Subscriptions()) != 0 {
		return false
	}
	cfg, _ := s.store.Config()
	return len(cfg) == 0
}

// setupFinish 向导一键完成：本机端口/监听 + 路由模式 + 局域网代理 + 系统代理，
// 一次渲染一次 apply；还没有可启用节点时只落盘设置并标记完成。
func (s *Server) setupFinish(w http.ResponseWriter, r *http.Request) {
	var in struct {
		MixedPort    int    `json:"mixed_port"`
		MixedListen  string `json:"mixed_listen"`
		RoutingMode  string `json:"routing_mode"`
		LanProxy     bool   `json:"lan_proxy"`
		LanSocksPort int    `json:"lan_socks_port"`
		LanHTTPPort  int    `json:"lan_http_port"`
		LanUser      string `json:"lan_user"`
		LanPass      string `json:"lan_pass"`
		Sysproxy     bool   `json:"sysproxy"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeErr(w, 400, "bad_request", "无法解析请求体")
		return
	}
	reserved := map[int]string{
		9090: "面板", 9091: "Clash API", 12345: "透明代理", 5354: "局域网 DNS", 53: "DNS",
	}
	checkPort := func(p int, what string) *apiError {
		if p < 1024 || p > 65535 {
			return &apiError{400, "bad_port", what + "端口需在 1024-65535 之间"}
		}
		if name, ok := reserved[p]; ok {
			return &apiError{400, "port_conflict", fmt.Sprintf("端口 %d 已被%s占用", p, name)}
		}
		return nil
	}

	set := s.store.Settings()
	prev := set
	if in.MixedPort > 0 {
		if aerr := checkPort(in.MixedPort, "本机代理"); aerr != nil {
			writeErr(w, aerr.status, aerr.kind, aerr.msg)
			return
		}
		set.MixedPort = in.MixedPort
	}
	if in.MixedListen != "" {
		switch in.MixedListen {
		case "127.0.0.1", "::1", "0.0.0.0", "::":
		default:
			writeErr(w, 400, "bad_listen", "监听地址只能是 127.0.0.1、::1、0.0.0.0 或 ::")
			return
		}
		set.MixedListen = in.MixedListen
	}
	switch in.RoutingMode {
	case "rule", "global", "direct":
		set.RoutingMode = in.RoutingMode
	}
	if in.LanSocksPort > 0 {
		if aerr := checkPort(in.LanSocksPort, "SOCKS5"); aerr != nil {
			writeErr(w, aerr.status, aerr.kind, aerr.msg)
			return
		}
		set.LanSocksPort = in.LanSocksPort
	}
	if in.LanHTTPPort > 0 {
		if aerr := checkPort(in.LanHTTPPort, "HTTP"); aerr != nil {
			writeErr(w, aerr.status, aerr.kind, aerr.msg)
			return
		}
		set.LanHTTPPort = in.LanHTTPPort
	}
	if in.LanProxy {
		// 与局域网代理页同一条规则：都留空 = 开放代理；要鉴权就两项都填
		set.LanUser = in.LanUser
		set.LanPass = in.LanPass
		if (set.LanUser == "") != (set.LanPass == "") {
			writeErr(w, 400, "bad_creds", "用户名和密码必须同时填写，或同时留空（留空=不鉴权）")
			return
		}
		if set.LanUser != "" && len(set.LanPass) < 8 {
			writeErr(w, 400, "weak_password", "密码至少 8 位")
			return
		}
		if set.LanSocksPort == set.LanHTTPPort {
			writeErr(w, 400, "port_conflict", "SOCKS5 与 HTTP 端口不能相同")
			return
		}
		if set.LanSocksPort == set.MixedPort || set.LanHTTPPort == set.MixedPort {
			writeErr(w, 400, "port_conflict", "端口已被 mixed 入站占用")
			return
		}
	}
	set.LanProxy = in.LanProxy
	set.SetupDone = true

	// 没有任何启用节点时渲染会失败（"没有启用的节点"）：设置照常落盘，
	// 标记向导完成，等用户在节点页启用后点「生成配置」。
	raw, rerr := s.renderConfig(set)
	if rerr != nil {
		if serr := s.store.SaveSettings(set); serr != nil {
			writeErr(w, 500, "save_failed", serr.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "applied": false, "reason": rerr.Error()})
		return
	}
	if serr := s.store.SaveSettings(set); serr != nil {
		writeErr(w, 500, "save_failed", serr.Error())
		return
	}
	actx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if aerr := s.app.Apply(actx, raw, "首次运行向导"); aerr != nil {
		_ = s.store.SaveSettings(prev)
		s.failSafeNetwork()
		writeErr(w, 400, "apply_failed", aerr.Error())
		return
	}
	if in.Sysproxy && runtime.GOOS == "windows" {
		port := set.MixedPort
		if port <= 0 {
			port = 7890
		}
		if err := sysProxySet(true, port, s.store.Dir()); err != nil {
			log.Printf("设置系统代理失败: %v", err)
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true, "applied": true})
}

// setupComplete 只标记向导完成（用户点了「跳过向导」）。
func (s *Server) setupComplete(w http.ResponseWriter, r *http.Request) {
	set := s.store.Settings()
	set.SetupDone = true
	if err := s.store.SaveSettings(set); err != nil {
		writeErr(w, 500, "save_failed", err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
