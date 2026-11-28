package server

import (
	"cxpalm/internal/store"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestQRLoginUsesOriginWhitelistSingleUseAndRevocableAuthorization(t *testing.T) {
	s, ts, _ := fixture(t)
	ticket, _, err := s.Store.CreateQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	body := `{"ticket":"` + ticket + `","name":"QR phone"}`
	post := func(origin, input string) *http.Response {
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/qr-login", strings.NewReader(input))
		req.Host = "cx.example"
		req.Header.Set("Origin", origin)
		response, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}
	if post("https://attacker.test", body).StatusCode != 403 {
		t.Fatal("跨来源兑换配对码")
	}
	if _, err := s.Store.SetIPPolicy(store.IPPolicy{Enabled: true, Entries: []string{"203.0.113.1"}}); err != nil {
		t.Fatal(err)
	}
	if post("https://cx.example", body).StatusCode != 403 {
		t.Fatal("扫码绕过 IP 白名单")
	}
	if _, err := s.Store.SetIPPolicy(store.IPPolicy{}); err != nil {
		t.Fatal(err)
	}
	if post("https://cx.example", strings.TrimSuffix(body, "}")+`,"remember":true}`).StatusCode != 400 {
		t.Fatal("接受额外字段")
	}
	if post("https://cx.example", body+`{}`).StatusCode != 400 {
		t.Fatal("接受多条请求")
	}
	response := post("https://cx.example", body)
	var value struct {
		Device store.Device `json:"device"`
		Token  string       `json:"token"`
	}
	if err := json.NewDecoder(response.Body).Decode(&value); err != nil || response.StatusCode != 200 || len(value.Token) != 64 {
		t.Fatal(response.Status, err)
	}
	if response.Header.Get("Cache-Control") != "no-store" || len(response.Cookies()) != 0 {
		t.Fatal("配对结果可缓存或泄露到浏览器 Cookie")
	}
	if post("https://cx.example", body).StatusCode != 401 {
		t.Fatal("配对码可重放")
	}
	if err := s.Store.Revoke(value.Device.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.Authorize(value.Token); !errors.Is(err, store.ErrUnauthorized) {
		t.Fatal("扫码授权无法撤销", err)
	}
	for i := 0; i < 12; i++ {
		response = post("https://cx.example", `{}`)
	}
	if response.StatusCode != 429 {
		t.Fatal("扫码请求未限速")
	}
}
