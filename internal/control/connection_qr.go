package control

import (
	"encoding/base64"
	"net/url"
	"strconv"
	"strings"

	"cxpalm/internal/store"
	"github.com/skip2/go-qrcode"
)

func connectionURL(origin string) string {
	if len(origin) > 1024 {
		return ""
	}
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(origin, "#") ||
		u.RawPath != "" || (u.Path != "" && u.Path != "/") {
		return ""
	}
	if u.Port() != "" {
		port, err := strconv.Atoi(u.Port())
		if err != nil || port < 1 || port > 65535 {
			return ""
		}
	}
	return strings.TrimRight(origin, "/") + "/cxpalm/"
}

// 片段中的短期凭据只由 App 扫码解析，不进入 HTTP 地址或请求日志。
func connectionQR(origin, ticket string) (string, string) {
	address := connectionURL(origin)
	if address == "" || !store.ValidQRLoginTicket(ticket) {
		return "", ""
	}
	address += "#cxpalm-pair=" + ticket
	image, err := qrcode.Encode(address, qrcode.Medium, -8)
	if err != nil {
		return "", ""
	}
	return address, "data:image/png;base64," + base64.StdEncoding.EncodeToString(image)
}
