package api

import (
	"errors"
	"net/http"
	"strconv"

	"central-server/internal/commands"
	"central-server/internal/storage"
)

func (a *API) registerCommandRoutes() {
	a.mux.Handle("POST /api/greenhouses/{uid}/commands", a.authed(a.createCommand))
	a.mux.Handle("GET /api/greenhouses/{uid}/commands", a.authed(a.listCommands))
}

// createCommand — команда каналу {"channel": "LIGHT_W", "value": 500} или смена режима {"mode": "MANUAL"}.
// Ответ 202: команда принята сервером; её судьбу показывает поле status.
func (a *API) createCommand(w http.ResponseWriter, r *http.Request, u *storage.User) {
	if ok, retry := a.commandsPerUser.TakeIfAllowed(strconv.FormatInt(u.ID, 10)); !ok {
		tooMany(w, retry, "слишком много команд, подождите")
		return
	}
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	var req commands.Request
	if !decodeJSON(w, r, &req) {
		return
	}
	cmd, err := a.Commands.Create(r.Context(), u, dev.UID, req)
	var verr *commands.ValidationError
	switch {
	case errors.As(err, &verr):
		writeError(w, http.StatusBadRequest, verr.Msg)
		return
	case errors.Is(err, commands.ErrForbidden):
		writeError(w, http.StatusForbidden, err.Error())
		return
	case err != nil:
		a.serverError(w, r, err)
		return
	}
	a.audit(r, u, "command.create", map[string]any{
		"id": cmd.ID, "device_uid": dev.UID, "channel": cmd.Channel, "mode": cmd.Mode, "value": cmd.Value, "status": cmd.Status,
	})
	writeJSON(w, http.StatusAccepted, cmd)
}

func (a *API) listCommands(w http.ResponseWriter, r *http.Request, u *storage.User) {
	dev, ok := a.greenhouse(w, r, u)
	if !ok {
		return
	}
	limit, err := queryInt64(r, "limit", 100)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit = min(max(limit, 1), 1000)
	list, err := a.Store.ListCommands(r.Context(), dev.UID, int(limit))
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}
