package dashboard

import (
	"errors"
	"net/http"
	"strings"

	"roboluked/internal/core"
)

func (s *Server) handleListStores(w http.ResponseWriter, r *http.Request) {
	if s.engine.Stores() == nil {
		writeError(w, http.StatusServiceUnavailable, "store manager is not configured")
		return
	}
	list, err := s.engine.Stores().ListStores(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	items := make([]map[string]any, 0, len(list))
	for _, st := range list {
		items = append(items, map[string]any{
			"name":          st.Name,
			"description":   s.engine.RedactString(st.Description),
			"exists":        st.Exists,
			"size_bytes":    st.SizeBytes,
			"updated_at":    s.formatTimePtr(st.UpdatedAt),
			"tables":        st.Tables,
			"table_count":   st.TableCount,
			"referenced_by": st.ReferencedBy,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stores": items,
		"count":  len(items),
	})
}

func (s *Server) handleGetStore(w http.ResponseWriter, r *http.Request) {
	if s.engine.Stores() == nil {
		writeError(w, http.StatusServiceUnavailable, "store manager is not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := core.ValidateStoreName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	detail, err := s.engine.Stores().InspectStore(r.Context(), name)
	if err != nil {
		if errors.Is(err, core.ErrStoreNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"store": map[string]any{
			"name":          detail.Name,
			"description":   s.engine.RedactString(detail.Description),
			"exists":        detail.Exists,
			"size_bytes":    detail.SizeBytes,
			"updated_at":    s.formatTimePtr(detail.UpdatedAt),
			"tables":        detail.Tables,
			"views":         detail.Views,
			"indexes":       detail.Indexes,
			"referenced_by": detail.ReferencedBy,
		},
	})
}

func (s *Server) handlePreviewStoreTable(w http.ResponseWriter, r *http.Request) {
	if s.engine.Stores() == nil {
		writeError(w, http.StatusServiceUnavailable, "store manager is not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := core.ValidateStoreName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	table := strings.TrimSpace(r.PathValue("table"))
	if table == "" {
		writeError(w, http.StatusBadRequest, "table name is required")
		return
	}
	limit, err := parseIntQuery(r, "limit", 50)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	offset, err := parseIntQuery(r, "offset", 0)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	preview, err := s.engine.Stores().PreviewStoreTable(r.Context(), name, table, limit, offset)
	if err != nil {
		if errors.Is(err, core.ErrStoreNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.engine.RedactAny(preview))
}

func (s *Server) handleUpdateStore(w http.ResponseWriter, r *http.Request) {
	if s.engine.Stores() == nil {
		writeError(w, http.StatusServiceUnavailable, "store manager is not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := core.ValidateStoreName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Description string `json:"description"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.engine.Stores().UpdateStoreDescription(r.Context(), name, req.Description); err != nil {
		if errors.Is(err, core.ErrStoreNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      "updated",
		"name":        name,
		"description": strings.TrimSpace(req.Description),
	})
}

func (s *Server) handleDeleteStore(w http.ResponseWriter, r *http.Request) {
	if s.engine.Stores() == nil {
		writeError(w, http.StatusServiceUnavailable, "store manager is not configured")
		return
	}
	name := strings.TrimSpace(r.PathValue("name"))
	if err := core.ValidateStoreName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	forcePtr, err := parseBoolQuery(r, "force")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	force := forcePtr != nil && *forcePtr
	if err := s.engine.Stores().DeleteStore(r.Context(), name, force); err != nil {
		switch {
		case errors.Is(err, core.ErrStoreNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		case errors.Is(err, core.ErrStoreInUse):
			writeError(w, http.StatusConflict, err.Error())
		default:
			writeError(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "deleted",
		"name":   name,
	})
}
