package store

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQRLoginIsHashedSingleUseAndRevocable(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first, status, err := db.CreateQRLogin()
	if err != nil || !ValidQRLoginTicket(first) || !status.Available || status.Expires > time.Now().Add(QRLoginLifetime).Unix() {
		t.Fatal(status, err)
	}
	var raw string
	if err := db.db.QueryRow("SELECT value FROM settings WHERE key=?", qrLoginKey).Scan(&raw); err != nil || strings.Contains(raw, first) {
		t.Fatal("配对明文进入数据库", err)
	}
	if _, _, err := db.RedeemQRLogin(strings.Repeat("0", 64), "Phone", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatal(err)
	}
	ticket, _, err := db.CreateQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RedeemQRLogin(first, "Phone", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("旧码仍可兑换", err)
	}
	device, token, err := db.RedeemQRLogin(ticket, "Phone", "203.0.113.1")
	if err != nil || len(token) != 64 || !db.Valid(device.ID) || device.Expires <= time.Now().Add(29*24*time.Hour).Unix() {
		t.Fatal(device, err)
	}
	status, err = db.QRLoginStatus()
	if err != nil || !status.Used || status.Available {
		t.Fatal(status, err)
	}
	if _, _, err = db.RedeemQRLogin(ticket, "Phone again", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("配对码重复使用", err)
	}
	events, err := db.DeviceEvents()
	if err != nil || len(events) != 1 || events[0].Action != "paired" {
		t.Fatal(events, err)
	}
	if err := db.Revoke(device.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Authorize(token); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("撤销后仍可连接", err)
	}
}

func TestQRLoginExpiresAndAccountChangesInvalidatePendingCode(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ticket, _, err := db.CreateQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	db.db.QueryRow("SELECT value FROM settings WHERE key=?", qrLoginKey).Scan(&raw)
	var record qrLoginRecord
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatal(err)
	}
	record.Expires = time.Now().Add(-time.Second).Unix()
	expired, _ := json.Marshal(record)
	if _, err := db.db.Exec("UPDATE settings SET value=? WHERE key=?", string(expired), qrLoginKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RedeemQRLogin(ticket, "Phone", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("过期配对码被接受", err)
	}
	ticket, _, err = db.CreateQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetLogin(LoginInput{Username: "owner", Password: "fixture-password-123456"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RedeemQRLogin(ticket, "Phone", ""); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("修改账号未使配对码失效", err)
	}
	status, err := db.QRLoginStatus()
	if err != nil || status.Available {
		t.Fatal(status, err)
	}
}

func TestConcurrentQRLoginAcrossProcessesCreatesOnlyOneDevice(t *testing.T) {
	root := t.TempDir()
	first, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ticket, _, err := first.CreateQRLogin()
	if err != nil {
		t.Fatal(err)
	}
	var successes atomic.Int32
	var wait sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			<-start
			db := first
			if i%2 != 0 {
				db = second
			}
			if _, _, err := db.RedeemQRLogin(ticket, "Phone", ""); err == nil {
				successes.Add(1)
			}
		}(i)
	}
	close(start)
	wait.Wait()
	devices, err := first.Devices()
	if err != nil || successes.Load() != 1 || len(devices) != 1 {
		t.Fatalf("配对并发结果 %d 个成功、%d 个设备：%v", successes.Load(), len(devices), err)
	}
}
