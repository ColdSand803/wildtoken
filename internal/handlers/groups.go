package handlers

import (
	"net/http"

	"github.com/liguangsheng/wildtoken/internal/apperr"
	"github.com/liguangsheng/wildtoken/internal/appstate"
	"github.com/liguangsheng/wildtoken/internal/db"
	"github.com/liguangsheng/wildtoken/internal/models"
)

// AdminListGroups 返回所有分组，以及各自的渠道数和令牌数。
func AdminListGroups(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		groups, err := db.ListGroups(r.Context(), state.DB)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusOK, groups)
	}
}

func AdminGetGroup(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		group, found, err := db.GetGroup(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("group not found"))
			return
		}
		apperr.WriteJSON(w, http.StatusOK, group)
	}
}

func AdminCreateGroup(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input models.GroupIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}

		group, err := db.CreateGroup(r.Context(), state.DB, &input)
		if err != nil {
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("group name already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}
		apperr.WriteJSON(w, http.StatusCreated, group)
	}
}

// AdminUpdateGroup 给分组改名。默认分组不能改名，因为管理员和文档都用这个名称
// 指代它。
func AdminUpdateGroup(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		var input models.GroupIn
		if err := decodeStrictJSON(w, r, &input); err != nil {
			apperr.WriteError(w, err)
			return
		}
		if err := input.Validate(); err != nil {
			apperr.WriteError(w, apperr.BadRequest(err.Error()))
			return
		}
		if id == models.DefaultGroupID && input.Name != db.DefaultGroupName {
			apperr.WriteError(w, apperr.BadRequest("the default group cannot be renamed"))
			return
		}

		group, found, err := db.UpdateGroup(r.Context(), state.DB, id, &input)
		if err != nil {
			if isUniqueViolation(err) {
				apperr.WriteError(w, apperr.BadRequest("group name already exists"))
				return
			}
			apperr.WriteError(w, err)
			return
		}
		if !found {
			apperr.WriteError(w, apperr.NotFound("group not found"))
			return
		}

		// 改名不影响路由，但控制台会在渠道旁显示分组名，所以清掉它的缓存视图。
		state.ModelsCache.Invalidate()
		apperr.WriteJSON(w, http.StatusOK, group)
	}
}

// AdminDeleteGroup 删除分组，并把其中的令牌移到默认分组。
func AdminDeleteGroup(state *appstate.State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := pathID(r)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		deleted, err := db.DeleteGroup(r.Context(), state.DB, id)
		if err != nil {
			apperr.WriteError(w, err)
			return
		}
		if !deleted {
			apperr.WriteError(w, apperr.NotFound("group not found"))
			return
		}

		// 令牌移走了，渠道的分组关系也级联删除，所以路由和对外公布的模型列表
		// 都会变。
		state.ModelsCache.Invalidate()
		state.Routing.Invalidate()
		w.WriteHeader(http.StatusNoContent)
	}
}
