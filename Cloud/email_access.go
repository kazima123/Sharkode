package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"

	bolt "go.etcd.io/bbolt"
)

type emailAccess struct {
	Enabled  bool   `json:"enabled"`
	Revision uint64 `json:"revision"`
}

var errEmailClosed = errors.New("email_login_disabled")

func readEmailAccess(tx *bolt.Tx) (emailAccess, error) {
	var p emailAccess
	if bucket(tx, "settings").Get([]byte("email-login")) == nil && os.Getenv("SHARKODE_EMAIL_LOGIN") == "1" {
		return emailAccess{Enabled: true}, nil
	}
	err := load(tx, "settings", "email-login", &p)
	return p, err
}

func (g *gateway) emailAvailability(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !g.emailEnabled(w) {
		return
	}
	// Older clients need mail delivery for every sign-in.
	var request struct{ Method string }
	if r.ContentLength != 0 {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&request); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	if request.Method != "password" && !g.codeMailReady() {
		http.Error(w, "mail_unavailable", 503)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (g *gateway) emailEnabled(w http.ResponseWriter) bool {
	err := g.biz.db.View(func(tx *bolt.Tx) error {
		p, e := readEmailAccess(tx)
		if e != nil {
			return e
		}
		if !p.Enabled {
			return errEmailClosed
		}
		return nil
	})
	if err != nil {
		emailAccessError(w, err)
		return false
	}
	return true
}
func (g *gateway) emailAvailable(w http.ResponseWriter) bool {
	if !g.emailEnabled(w) {
		return false
	}
	if !g.codeMailReady() {
		http.Error(w, "mail_unavailable", 503)
		return false
	}
	return true
}
func emailAccessError(w http.ResponseWriter, err error) {
	if errors.Is(err, errEmailClosed) {
		http.Error(w, errEmailClosed.Error(), 503)
		return
	}
	http.Error(w, "email_configuration_unavailable", 503)
}
func (g *gateway) adminEmailAccess(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var p emailAccess
	if r.Method == "POST" {
		var in struct {
			Enabled  *bool
			Revision *uint64
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || in.Enabled == nil || in.Revision == nil {
			http.Error(w, "请选择邮箱登录状态并刷新版本", 400)
			return
		}
		err := g.biz.db.Update(func(tx *bolt.Tx) error {
			var err error
			p, err = readEmailAccess(tx)
			if err != nil {
				return err
			}
			if p.Revision != *in.Revision {
				return errConflict
			}
			if p.Enabled == *in.Enabled {
				return nil
			}
			p.Enabled = *in.Enabled
			p.Revision++
			if err = save(tx, "settings", "email-login", p); err != nil {
				return err
			}
			action := "关闭邮箱验证码登录"
			if p.Enabled {
				action = "开启邮箱验证码登录"
			}
			return writeAudit(tx, who(r).Name, action, "")
		})
		if err != nil {
			teamResult(w, err)
			return
		}
	} else {
		if err := g.biz.db.View(func(tx *bolt.Tx) error { var e error; p, e = readEmailAccess(tx); return e }); err != nil {
			emailAccessError(w, err)
			return
		}
	}
	respond(w, struct {
		emailAccess
		DeliveryReady bool `json:"deliveryReady"`
	}{p, g.codeMailReady()})
}
