package store

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const qrLoginKey = "qr-login-v1"
const QRLoginLifetime = 2 * time.Minute

type QRLoginStatus struct {
	ID        string `json:"id"`
	Expires   int64  `json:"expires"`
	Available bool   `json:"available"`
	Used      bool   `json:"used"`
}
type qrLoginRecord struct {
	ID       string `json:"id"`
	Hash     string `json:"hash"`
	Expires  int64  `json:"expires"`
	Revision string `json:"revision"`
	Used     bool   `json:"used"`
}

func ValidQRLoginTicket(ticket string) bool {
	return len(ticket) == 64 && strings.Trim(ticket, "0123456789abcdef") == ""
}
func (s *Store) CreateQRLogin() (string, QRLoginStatus, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return "", QRLoginStatus{}, err
	}
	defer tx.Rollback()
	var account string
	err = tx.QueryRow("SELECT value FROM settings WHERE key=?", loginKey).Scan(&account)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", QRLoginStatus{}, err
	}
	ticket := Secret()
	record := qrLoginRecord{ID: Secret()[:32], Hash: Hash(ticket), Expires: time.Now().Add(QRLoginLifetime).Unix(), Revision: loginRevision(account)}
	raw, err := json.Marshal(record)
	if err != nil {
		return "", QRLoginStatus{}, err
	}
	// 只保留最近一次主动生成的配对码，数据库不保存可兑换的明文。
	if _, err = tx.Exec("INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", qrLoginKey, string(raw)); err != nil {
		return "", QRLoginStatus{}, err
	}
	if err = tx.Commit(); err != nil {
		return "", QRLoginStatus{}, err
	}
	return ticket, QRLoginStatus{ID: record.ID, Expires: record.Expires, Available: true}, nil
}
func (s *Store) QRLoginStatus() (QRLoginStatus, error) {
	var raw string
	err := s.db.QueryRow("SELECT value FROM settings WHERE key=?", qrLoginKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return QRLoginStatus{}, nil
	}
	if err != nil {
		return QRLoginStatus{}, err
	}
	var record qrLoginRecord
	if json.Unmarshal([]byte(raw), &record) != nil {
		return QRLoginStatus{}, errors.New("Cannot read QR login status")
	}
	account, err := s.loginRecord()
	if err != nil {
		return QRLoginStatus{}, err
	}
	return QRLoginStatus{record.ID, record.Expires, !record.Used && record.Expires > time.Now().Unix() && record.Revision == loginRevision(account), record.Used}, nil
}
func (s *Store) RedeemQRLogin(ticket, name, ip string) (Device, string, error) {
	if !ValidQRLoginTicket(ticket) || !validLoginName(name) {
		return Device{}, "", ErrUnauthorized
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Device{}, "", err
	}
	defer tx.Rollback()
	var raw, account string
	if err = tx.QueryRow("SELECT value FROM settings WHERE key=?", qrLoginKey).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrUnauthorized
		}
		return Device{}, "", err
	}
	var record qrLoginRecord
	if json.Unmarshal([]byte(raw), &record) != nil || record.Used || record.Expires <= time.Now().Unix() ||
		subtle.ConstantTimeCompare([]byte(record.Hash), []byte(Hash(ticket))) != 1 {
		return Device{}, "", ErrUnauthorized
	}
	err = tx.QueryRow("SELECT value FROM settings WHERE key=?", loginKey).Scan(&account)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Device{}, "", err
	}
	if record.Revision != loginRevision(account) {
		return Device{}, "", ErrUnauthorized
	}
	record.Used, record.Hash = true, ""
	consumed, err := json.Marshal(record)
	if err != nil {
		return Device{}, "", err
	}
	// 消耗配对码、创建设备和写入审计同事务提交，重扫或并发请求不能重复授权。
	result, err := tx.Exec("UPDATE settings SET value=? WHERE key=? AND value=?", string(consumed), qrLoginKey, raw)
	if err != nil {
		return Device{}, "", err
	}
	if changed, err := result.RowsAffected(); err != nil || changed != 1 {
		return Device{}, "", ErrUnauthorized
	}
	now := time.Now()
	token := Secret()
	device := Device{ID: Secret()[:32], Name: name, Created: now.Unix(), Expires: now.Add(RememberLogin).Unix(), LastIP: ip}
	if _, err = tx.Exec("INSERT INTO devices(id,hash,name,created,expires,last_ip) VALUES(?,?,?,?,?,?)", device.ID, Hash(token), device.Name, device.Created, device.Expires, ip); err != nil {
		return Device{}, "", err
	}
	if _, err = tx.Exec("INSERT INTO device_events(device,name,action,at,ip) VALUES(?,?,'paired',?,?)", device.ID, device.Name, device.Created, ip); err != nil {
		return Device{}, "", err
	}
	if err = tx.Commit(); err != nil {
		return Device{}, "", err
	}
	return device, token, nil
}
