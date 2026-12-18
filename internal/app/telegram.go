package app

import (
	"log/slog"
	"net/http"

	"github.com/razzie-cloud/watchtower/internal/logging"
	"github.com/razzie-cloud/watchtower/internal/telegram"
	"github.com/razzie-cloud/watchtower/internal/web"
)

func (a *Server) telegramChange(w http.ResponseWriter, r *http.Request) {
	u := user(r)
	lang := web.SelectLanguage(r.Header.Get("Accept-Language"))
	action := r.PathValue("action")
	if action == "configure" && !u.Admin {
		reply(w, 403, map[string]string{"error": lang.T("Administrator access required.")})
		return
	}
	var in struct {
		telegram.Input
		Revision *int64
	}
	var result telegram.Result
	err := telegram.ErrChange
	if decode(r, &in) && in.Revision != nil {
		in.Input.Revision = *in.Revision
		if action == "configure" {
			err = a.store.Telegram.Configure(r.Context(), in.Input)
		} else {
			result, err = a.store.Telegram.Change(r.Context(), u.ID, lang, action, in.Input)
		}
	}
	if err != nil {
		status := http.StatusConflict
		var message string
		switch {
		case err == telegram.ErrConfirm || err == telegram.ErrBot:
			message = lang.T(err.Error())
		case action != "configure":
			message = lang.T(telegram.ErrChange.Error())
		case err == telegram.ErrChange:
			message = lang.T("Bot settings changed. Reload the page and try again.")
		default:
			status = http.StatusInternalServerError
			logging.Fail(r.Context(), slog.LevelError, "telegram_configure", err)
			message = lang.T("Watchtower could not save the bot settings. Check the server logs and try again.")
		}
		reply(w, status, map[string]any{"error": message, "confirm": err == telegram.ErrConfirm})
		return
	}
	reply(w, 200, result)
}
