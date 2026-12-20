package web

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/mtoconno/mise/internal/cookcsv"
	"github.com/mtoconno/mise/internal/store"
)

// exportCook serves a cook as a CSV file to download and share (format:
// package cookcsv; `mise import` reads it back).
func (s *Server) exportCook(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ctx := r.Context()
	c, err := s.Store.GetCook(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, err)
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	rs, err := s.Store.Readings(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	ps, err := s.Store.Predictions(ctx, id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	sp, err := s.Store.Events(ctx, id, store.EventSpritz)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, cookcsv.FileName(c)))
	if err := cookcsv.Write(w, c, rs, ps, sp, time.Now()); err != nil && s.Log != nil {
		s.Log.Warn("export cook", "id", id, "err", err)
	}
}
