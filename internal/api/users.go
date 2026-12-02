package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"central-server/internal/auth"
	"central-server/internal/storage"
)

func (a *API) registerAuthRoutes() {
	a.mux.HandleFunc("POST /api/auth/login", a.login)
	a.mux.Handle("GET /api/auth/me", a.authed(a.me))
	a.mux.Handle("GET /api/users", a.authed(a.listUsers, auth.RoleEngineer))
	a.mux.Handle("POST /api/users", a.authed(a.createUser, auth.RoleEngineer))
	a.mux.Handle("PATCH /api/users/{id}", a.authed(a.updateUser, auth.RoleEngineer))
	a.mux.Handle("DELETE /api/users/{id}", a.authed(a.deleteUser, auth.RoleEngineer))
}

type userHandler func(w http.ResponseWriter, r *http.Request, u *storage.User)

// authed требует авторизацию; если roles заданы — одну из этих ролей.
func (a *API) authed(h userHandler, roles ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, _, err := a.Auth.Authenticate(r, false)
		if errors.Is(err, auth.ErrUnauthorized) {
			writeError(w, http.StatusUnauthorized, "требуется авторизация")
			return
		}
		if err != nil {
			a.serverError(w, r, err)
			return
		}
		if len(roles) > 0 {
			allowed := false
			for _, role := range roles {
				allowed = allowed || role == u.Role
			}
			if !allowed {
				writeError(w, http.StatusForbidden, "недостаточно прав")
				return
			}
		}
		h(w, r, u)
	})
}

// audit записывает действие пользователя в журнал; ошибка записи не ломает запрос.
func (a *API) audit(r *http.Request, u *storage.User, action string, details any) {
	if err := a.Store.AddAudit(r.Context(), u.ID, action, details); err != nil {
		a.Log.Error("audit", "action", action, "err", err)
	}
}

// dummyHash выравнивает время ответа при несуществующем логине.
var dummyHash, _ = auth.HashPassword("dummy-password")

func (a *API) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Login = strings.TrimSpace(req.Login)

	// защита от подбора пароля: неудачные попытки ограничены на пару «адрес + логин» и на адрес
	ip := clientIP(r)
	accountKey := ip + "\x00" + strings.ToLower(req.Login)
	okAccount, retry1 := a.loginPerAccount.Allow(accountKey)
	okIP, retry2 := a.loginPerIP.Allow(ip)
	if !okAccount || !okIP {
		tooMany(w, max(retry1, retry2), "слишком много неудачных попыток входа, попробуйте позже")
		return
	}
	fail := func() {
		a.loginPerAccount.Take(accountKey)
		a.loginPerIP.Take(ip)
		a.Log.Warn("неудачный вход", "login", req.Login, "ip", ip)
		writeError(w, http.StatusUnauthorized, "неверный логин или пароль")
	}

	u, err := a.Store.GetUserByLogin(r.Context(), req.Login)
	if errors.Is(err, storage.ErrNotFound) {
		auth.CheckPassword(dummyHash, req.Password) // время ответа не выдаёт, есть ли такой логин
		fail()
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if !auth.CheckPassword(u.PasswordHash, req.Password) {
		fail()
		return
	}
	token, exp, err := a.Auth.IssueToken(u)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "expires_at": exp, "user": u})
}

func (a *API) me(w http.ResponseWriter, r *http.Request, u *storage.User) {
	uids, err := a.Store.DevicesForUser(r.Context(), u.ID)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": u, "assigned_greenhouses": uids})
}

func (a *API) listUsers(w http.ResponseWriter, r *http.Request, _ *storage.User) {
	users, err := a.Store.ListUsers(r.Context())
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, users)
}

func (a *API) createUser(w http.ResponseWriter, r *http.Request, u *storage.User) {
	var req struct {
		Login    string `json:"login"`
		Password string `json:"password"`
		Role     string `json:"role"`
		FullName string `json:"full_name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Login = strings.TrimSpace(req.Login)
	if req.Login == "" {
		writeError(w, http.StatusBadRequest, "login обязателен")
		return
	}
	if !auth.ValidRole(req.Role) {
		writeError(w, http.StatusBadRequest, "role должен быть STUDENT, TEACHER или ENGINEER")
		return
	}
	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created, err := a.Store.CreateUser(r.Context(), req.Login, hash, req.Role, strings.TrimSpace(req.FullName))
	if errors.Is(err, storage.ErrConflict) {
		writeError(w, http.StatusConflict, "пользователь с таким логином уже есть")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	a.audit(r, u, "user.create", map[string]any{"id": created.ID, "login": created.Login, "role": created.Role})
	writeJSON(w, http.StatusCreated, created)
}

func (a *API) updateUser(w http.ResponseWriter, r *http.Request, u *storage.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "некорректный id")
		return
	}
	var req struct {
		Password *string `json:"password"`
		Role     *string `json:"role"`
		FullName *string `json:"full_name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	target, err := a.Store.GetUser(r.Context(), id)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "пользователь не найден")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	patch := storage.UserPatch{FullName: req.FullName}
	changed := []string{}
	if req.FullName != nil {
		changed = append(changed, "full_name")
	}
	if req.Role != nil && *req.Role != target.Role {
		if !auth.ValidRole(*req.Role) {
			writeError(w, http.StatusBadRequest, "role должен быть STUDENT, TEACHER или ENGINEER")
			return
		}
		if target.Role == auth.RoleEngineer && a.lastEngineer(w, r) {
			return
		}
		patch.Role = req.Role
		changed = append(changed, "role")
	}
	if req.Password != nil {
		hash, err := auth.HashPassword(*req.Password)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		patch.PasswordHash = &hash
		changed = append(changed, "password")
	}
	updated, err := a.Store.UpdateUser(r.Context(), id, patch)
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if patch.Role != nil && a.Live != nil {
		a.Live.RefreshAccess() // роль изменилась — пересчитать доступ открытых live-соединений
	}
	a.audit(r, u, "user.update", map[string]any{"id": id, "login": updated.Login, "changed": changed,
		"old": map[string]string{"role": target.Role, "full_name": target.FullName},
		"new": map[string]string{"role": updated.Role, "full_name": updated.FullName}})
	writeJSON(w, http.StatusOK, updated)
}

func (a *API) deleteUser(w http.ResponseWriter, r *http.Request, u *storage.User) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "некорректный id")
		return
	}
	if id == u.ID {
		writeError(w, http.StatusConflict, "нельзя удалить самого себя")
		return
	}
	target, err := a.Store.GetUser(r.Context(), id)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "пользователь не найден")
		return
	}
	if err != nil {
		a.serverError(w, r, err)
		return
	}
	if target.Role == auth.RoleEngineer && a.lastEngineer(w, r) {
		return
	}
	if err := a.Store.DeleteUser(r.Context(), id); err != nil {
		a.serverError(w, r, err)
		return
	}
	if a.Live != nil {
		a.Live.RefreshAccess()
	}
	a.audit(r, u, "user.delete", map[string]any{"id": id, "login": target.Login})
	w.WriteHeader(http.StatusNoContent)
}

// lastEngineer отвечает ошибкой и возвращает true, если в системе остался один ENGINEER.
func (a *API) lastEngineer(w http.ResponseWriter, r *http.Request) bool {
	n, err := a.Store.CountUsersByRole(r.Context(), auth.RoleEngineer)
	if err != nil {
		a.serverError(w, r, err)
		return true
	}
	if n <= 1 {
		writeError(w, http.StatusConflict, "в системе должен остаться хотя бы один ENGINEER")
		return true
	}
	return false
}
