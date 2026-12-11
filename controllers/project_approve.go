package controllers

import (
	"net/http"
	"strconv"

	"github.com/gorilla/mux"
	"github.com/kossiitkgp/kwoc-backend/v2/middleware"
	"github.com/kossiitkgp/kwoc-backend/v2/models"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"

	"gorm.io/gorm"
)

// ApproveProject godoc
//
//	@Summary		Approves a project
//	@Description	Approves a project given its ID. Only a project that is still pending review can be approved. Approving an already decided project does not change its conclusion.
//	@Accept			plain
//	@Produce		json
//	@Success		200	{object}	map[string]string	"Project approved successfully."
//	@Failure		400	{object}	utils.HTTPMessage	"Project ID not provided or invalid."
//	@Failure		401	{object}	utils.HTTPMessage	"Error: Unauthorized access. Admins only."
//	@Failure		403	{object}	utils.HTTPMessage	"Project has already been reviewed."
//	@Failure		404	{object}	utils.HTTPMessage	"Project does not exist."
//	@Failure		500	{object}	utils.HTTPMessage	"Error approving project."
//	@Router			/project/{id}/approve [post]
func ApproveProject(w http.ResponseWriter, r *http.Request) {
	app := r.Context().Value(middleware.APP_CTX_KEY).(*middleware.App)
	db := app.Db

	isAdmin := r.Context().Value(middleware.LOGIN_CTX_IS_ADMIN_KEY).(bool)
	if !isAdmin {
		utils.LogWarnAndRespond(r, w, "Error: Unauthorized access. Admins only.", http.StatusUnauthorized)
		return
	}

	projectId, ok := parseProjectId(r, w)
	if !ok {
		return
	}

	txErr := db.Transaction(func(tx *gorm.DB) error {
		project := models.Project{}
		loadTx := tx.
			Clauses(clauseForUpdate()).
			Table("projects").
			Where("id = ?", projectId).
			First(&project)

		if loadTx.Error != nil {
			if loadTx.Error == gorm.ErrRecordNotFound {
				utils.LogWarnAndRespond(r, w, "Error: Project does not exist.", http.StatusNotFound)
				return loadTx.Error
			}
			utils.LogErrAndRespond(r, w, loadTx.Error, "Error fetching project from the database.", http.StatusInternalServerError)
			return loadTx.Error
		}

		// A decision is final and cannot be changed by a repeated/concurrent
		// approval. Both APPROVED and REJECTED are already-decided states.
		if project.State != models.ProjectStatePending {
			utils.LogWarnAndRespond(
				r,
				w,
				"Error: Project has already been reviewed; its conclusion cannot be changed.",
				http.StatusForbidden,
			)
			return errProjectAlreadyReviewed
		}

		// Conditional transition: only a still-pending row can be flipped to
		// approved. The WHERE clause makes the operation safe even if the lock
		// semantics were ever bypassed (RowsAffected == 0 means someone else
		// decided first).
		approveTx := tx.
			Table("projects").
			Where("id = ? AND state = ?", projectId, models.ProjectStatePending).
			Updates(map[string]interface{}{
				"state":          models.ProjectStateApproved,
				"project_status": true,
				"status_remark":  "",
			})

		if approveTx.Error != nil {
			utils.LogErrAndRespond(r, w, approveTx.Error, "Error updating project status in the database.", http.StatusInternalServerError)
			return approveTx.Error
		}

		if approveTx.RowsAffected == 0 {
			utils.LogWarnAndRespond(
				r,
				w,
				"Error: Project has already been reviewed; its conclusion cannot be changed.",
				http.StatusForbidden,
			)
			return errProjectAlreadyReviewed
		}

		return nil
	})

	if txErr != nil {
		return
	}

	utils.RespondWithJson(r, w, map[string]string{"message": "Project approved successfully."})
}

// RejectProjectReqFields carries the mandatory reason for a rejection.
type RejectProjectReqFields struct {
	// Remark explaining why the project was rejected / what must change.
	StatusRemark string `json:"status_remark"`
}

// RejectProject godoc
//
//	@Summary		Rejects a project
//	@Description	Rejects a pending project given its ID, recording a remark with the reason. Only pending projects can be rejected; an already decided project keeps its conclusion.
//	@Accept			json
//	@Produce		json
//	@Param			request	body		RejectProjectReqFields	true	"Reason for rejecting the project."
//	@Success		200		{object}	map[string]string		"Project rejected successfully."
//	@Failure		400		{object}	utils.HTTPMessage		"Project ID not provided/invalid or missing remark."
//	@Failure		401		{object}	utils.HTTPMessage		"Error: Unauthorized access. Admins only."
//	@Failure		403		{object}	utils.HTTPMessage		"Project has already been reviewed."
//	@Failure		404		{object}	utils.HTTPMessage		"Project does not exist."
//	@Failure		500		{object}	utils.HTTPMessage		"Error rejecting project."
//	@Router			/project/{id}/reject [post]
func RejectProject(w http.ResponseWriter, r *http.Request) {
	app := r.Context().Value(middleware.APP_CTX_KEY).(*middleware.App)
	db := app.Db

	isAdmin := r.Context().Value(middleware.LOGIN_CTX_IS_ADMIN_KEY).(bool)
	if !isAdmin {
		utils.LogWarnAndRespond(r, w, "Error: Unauthorized access. Admins only.", http.StatusUnauthorized)
		return
	}

	projectId, ok := parseProjectId(r, w)
	if !ok {
		return
	}

	reqFields := RejectProjectReqFields{}
	if err := utils.DecodeJSONBody(r, &reqFields); err != nil {
		utils.LogErrAndRespond(r, w, err, "Error decoding request JSON body.", http.StatusBadRequest)
		return
	}

	if reqFields.StatusRemark == "" {
		utils.LogWarnAndRespond(r, w, "Error: A non-empty status_remark is required to reject a project.", http.StatusBadRequest)
		return
	}

	txErr := db.Transaction(func(tx *gorm.DB) error {
		project := models.Project{}
		loadTx := tx.
			Clauses(clauseForUpdate()).
			Table("projects").
			Where("id = ?", projectId).
			First(&project)

		if loadTx.Error != nil {
			if loadTx.Error == gorm.ErrRecordNotFound {
				utils.LogWarnAndRespond(r, w, "Error: Project does not exist.", http.StatusNotFound)
				return loadTx.Error
			}
			utils.LogErrAndRespond(r, w, loadTx.Error, "Error fetching project from the database.", http.StatusInternalServerError)
			return loadTx.Error
		}

		if project.State != models.ProjectStatePending {
			utils.LogWarnAndRespond(
				r,
				w,
				"Error: Project has already been reviewed; its conclusion cannot be changed.",
				http.StatusForbidden,
			)
			return errProjectAlreadyReviewed
		}

		rejectTx := tx.
			Table("projects").
			Where("id = ? AND state = ?", projectId, models.ProjectStatePending).
			Updates(map[string]interface{}{
				"state":          models.ProjectStateRejected,
				"project_status": false,
				"status_remark":  reqFields.StatusRemark,
			})

		if rejectTx.Error != nil {
			utils.LogErrAndRespond(r, w, rejectTx.Error, "Error updating project status in the database.", http.StatusInternalServerError)
			return rejectTx.Error
		}

		if rejectTx.RowsAffected == 0 {
			utils.LogWarnAndRespond(
				r,
				w,
				"Error: Project has already been reviewed; its conclusion cannot be changed.",
				http.StatusForbidden,
			)
			return errProjectAlreadyReviewed
		}

		return nil
	})

	if txErr != nil {
		return
	}

	utils.RespondWithJson(r, w, map[string]string{"message": "Project rejected successfully."})
}

// parseProjectId extracts and validates the {id} path variable.
// The bool return is false when an error response has already been written.
func parseProjectId(r *http.Request, w http.ResponseWriter) (int, bool) {
	reqParams := mux.Vars(r)
	if reqParams["id"] == "" {
		utils.LogWarnAndRespond(r, w, "Error: Project ID not provided in the request URL.", http.StatusBadRequest)
		return 0, false
	}

	projectId, err := strconv.Atoi(reqParams["id"])
	if err != nil {
		utils.LogErrAndRespond(r, w, err, "Error parsing project ID.", http.StatusBadRequest)
		return 0, false
	}

	return projectId, true
}
