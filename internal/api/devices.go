package api

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"central-server/internal/auth"
	"central-server/internal/storage"
)

func (a *API) registerDeviceRoutes() {
	a.mux.Handle("POST /api/devices", a.authed(a.registerDevice, auth.RoleEngineer))
	a.mux.Handle("PATCH /api/devices/{uid}", a.authed(a.renameDevice, auth.RoleEngineer))
	a.mux.Handle("POST /api/devices/{uid}/token", a.authed(a.rotateDeviceToken, auth.RoleEngineer))
}

var uidRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// registerDevice регистрирует теплицу и один раз возвращает её токен.
func (a *API) registerDevice(w http.ResponseWriter, r *http.Request, u *storage.User) {
	var req struct {
		UID  string `json:"uid"`
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.UID = strings.TrimSpace(req.UID)
	req.Name = strings.TrimSpace(req.Name)
	if !uidRe.MatchString(req.UID) {
		writeError(w, http.StatusBadRequest, "uid: 1–64 символа из латинских букв, цифр и _ . -")
		return
	}
	if req.Name == "" {
		req.Name = req.UID
	}
	token, hash, err := auth.NewDeviceToken()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	dev, err := a.Store.CreateDevice(r.Context(), req.UID, req.Name, hash)
	if errors.Is(err, storage.ErrConflict) {
		writeError(w, http.StatusConflict, "теплица с таким uid уже зарегистрирована")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.audit(r, u, "device.register", map[string]any{"uid": dev.UID, "name": dev.Name})
	writeJSON(w, http.StatusCreated, map[string]any{"device": dev, "device_token": token})
}

func (a *API) renameDevice(w http.ResponseWriter, r *http.Request, u *storage.User) {
	uid := r.PathValue("uid")
	var req struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name обязателен")
		return
	}
	old, err := a.Store.GetDevice(r.Context(), uid)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "теплица не найдена")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	err = a.Store.RenameDevice(r.Context(), uid, req.Name)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "теплица не найдена")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	dev, err := a.Store.GetDevice(r.Context(), uid)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.audit(r, u, "device.rename", map[string]any{"uid": uid, "old_name": old.Name, "name": req.Name})
	writeJSON(w, http.StatusOK, dev)
}

// rotateDeviceToken выдаёт теплице новый токен; старый перестаёт действовать сразу.
func (a *API) rotateDeviceToken(w http.ResponseWriter, r *http.Request, u *storage.User) {
	uid := r.PathValue("uid")
	token, hash, err := auth.NewDeviceToken()
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	err = a.Store.SetDeviceToken(r.Context(), uid, hash)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "теплица не найдена")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if a.Devices != nil {
		a.Devices.Disconnect(uid)
	}
	a.audit(r, u, "device.token_rotate", map[string]any{"uid": uid})
	writeJSON(w, http.StatusOK, map[string]any{"device_token": token})
}
