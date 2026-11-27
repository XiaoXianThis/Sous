package httpapi

import (
	"net/http"

	"github.com/XiaoXianThis/Sous/apps/core/internal/botdriver"
)

func (s *Server) listBotDrivers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Combinations []botdriver.Profile `json:"combinations"`
	}{Combinations: botdriver.Qualified()})
}
