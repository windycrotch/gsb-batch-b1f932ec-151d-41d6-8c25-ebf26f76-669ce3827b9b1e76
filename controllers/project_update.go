package controllers

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/kossiitkgp/kwoc-backend/v2/middleware"
	"github.com/kossiitkgp/kwoc-backend/v2/models"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"

	"gorm.io/gorm"
)

type UpdateProjectReqFields struct {
	// Id of the project in the database (required)
	Id uint `json:"id"`
	// Name of the project
	Name string `json:"name"`
	// Description for the project
	Description string `json:"description"`
	// List of tags for the project
	Tags []string `json:"tags"`
	// Mentor's username
	MentorUsername string `json:"mentor_username"`
	// Secondary mentor's username (if updated)
	SecondaryMentorUsername string `json:"secondary_mentor_username"`
	// Link to the repository of the project
	RepoLink string `json:"repo_link"`
	// Link to a communication channel/platform
	CommChannel string `json:"comm_channel"`
	// Link to the project's README file
	ReadmeLink string `json:"readme_link"`
}

// UpdateProject godoc
//
// @Summary		Update Project Details
// @Description	Update project details for the provided project ID.
// @Accept			json
// @Produce		json
// @Param			request	body		UpdateProjectReqFields	true	"Fields required for Project update."
// @Success		200		{object}	utils.HTTPMessage	"Project successfully updated."
// @Failure		401		{object}	utils.HTTPMessage	"Login username and mentor username do not match."
// @Failure		400		{object}	utils.HTTPMessage	"Error decoding request JSON body."
// @Failure		400		{object}	utils.HTTPMessage	"Mentor `username` does not exists."
// @Failure		400		{object}	utils.HTTPMessage	"Invalid Details: Could not update mentor details"
// @Failure		400		{object}	utils.HTTPMessage	"Error: Project `repo_link` does not exist."
// @Failure		400		{object}	utils.HTTPMessage	"Error: Mentor `username` does not own the project with ID `id`."
// @Failure		400		{object}	utils.HTTPMessage	"Error: Secondary mentor `secondary_mentor_username` cannot be same as primary mentor."
// @Failure		403		{object}	utils.HTTPMessage	"Approved project is frozen: repo link and primary mentor cannot be modified."
// @Failure		409		{object}	utils.HTTPMessage	"Error: Project `repo_link` already exists."
// @Failure		500		{object}	utils.HTTPMessage	"Error updating the project."
// @Failure		500		{object}	utils.HTTPMessage	"Database error."
// @Failure		500		{object}	utils.HTTPMessage	"Error fetching secondary mentor `secondary_mentor_username`."
//
// @Security		JWT
//
// @Router			/project/ [put]
func UpdateProject(w http.ResponseWriter, r *http.Request) {
	app := r.Context().Value(middleware.APP_CTX_KEY).(*middleware.App)
	db := app.Db

	reqFields := UpdateProjectReqFields{}

	err := utils.DecodeJSONBody(r, &reqFields)
	if err != nil {
		utils.LogErrAndRespond(r, w, err, "Error decoding request JSON body.", http.StatusBadRequest)
		return
	}

	login_username := r.Context().Value(middleware.LoginCtxKey(middleware.LOGIN_CTX_USERNAME_KEY))

	err = utils.DetectSessionHijackAndRespond(r, w, reqFields.MentorUsername, login_username.(string), "Login username and mentor username do not match.")
	if err != nil {
		return
	}

	// Serialize concurrent updates/approvals on the same project. The row lock
	// is held until the transaction commits, so an update racing an approval
	// resolves to exactly one explainable outcome rather than a mixed state.
	txErr := db.Transaction(func(tx *gorm.DB) error {
		project := models.Project{}
		loadTx := tx.
			Clauses(clauseForUpdate()).
			Preload("Mentor").
			Preload("SecondaryMentor").
			Table("projects").
			Where("id = ?", reqFields.Id).
			First(&project)

		if loadTx.Error != nil {
			if loadTx.Error == gorm.ErrRecordNotFound {
				utils.LogErrAndRespond(
					r,
					w,
					loadTx.Error,
					fmt.Sprintf("Error: Project `%s` does not exist.", reqFields.RepoLink),
					http.StatusBadRequest,
				)
				return loadTx.Error
			}

			utils.LogErrAndRespond(r, w, loadTx.Error, "Database error.", http.StatusInternalServerError)
			return loadTx.Error
		}

		if project.Mentor.Username != login_username {
			ownershipErr := fmt.Errorf("mentor does not own project")
			utils.LogErrAndRespond(
				r,
				w,
				ownershipErr,
				fmt.Sprintf("Error: Mentor `%s` does not own the project with ID `%d`.", login_username, project.ID),
				http.StatusBadRequest,
			)
			return ownershipErr
		}

		// An approved project is frozen. Its repository link and primary mentor
		// ownership are part of the approved conclusion and can no longer be
		// changed. The attempt is rejected with an identifiable error.
		if project.State == models.ProjectStateApproved {
			if reqFields.RepoLink != project.RepoLink || reqFields.MentorUsername != project.Mentor.Username {
				frozenErr := fmt.Errorf("approved project is frozen")
				utils.LogErrAndRespond(
					r,
					w,
					frozenErr,
					fmt.Sprintf("Error: Approved project with ID `%d` is frozen. Its repository link and primary mentor cannot be modified.", project.ID),
					http.StatusForbidden,
				)
				return frozenErr
			}
		}

		// Attempt to fetch secondary mentor from the database
		secondaryMentor := models.Mentor{}
		if reqFields.SecondaryMentorUsername != "" {
			if reqFields.MentorUsername == reqFields.SecondaryMentorUsername {
				secErr := fmt.Errorf("secondary mentor cannot be same as primary mentor")
				utils.LogErrAndRespond(
					r,
					w,
					secErr,
					fmt.Sprintf("Error: Secondary mentor `%s` cannot be same as primary mentor.", reqFields.SecondaryMentorUsername),
					http.StatusBadRequest,
				)
				return secErr
			}

			secTx := tx.Table("mentors").Where("username = ?", reqFields.SecondaryMentorUsername).First(&secondaryMentor)

			if secTx.Error != nil && secTx.Error != gorm.ErrRecordNotFound {
				utils.LogErrAndRespond(
					r,
					w,
					secTx.Error,
					fmt.Sprintf("Error fetching secondary mentor `%s`.", reqFields.SecondaryMentorUsername),
					http.StatusInternalServerError,
				)
				return secTx.Error
			}
		}

		updates := map[string]interface{}{
			"name":           reqFields.Name,
			"description":    reqFields.Description,
			"tags":           strings.Join(reqFields.Tags, ","),
			"comm_channel":   reqFields.CommChannel,
			"readme_link":    reqFields.ReadmeLink,
			"project_status": project.ProjectStatus,
		}

		// Only move the repo link for non-approved projects. Approved projects
		// keep their approved link (the frozen check above rejects a differing
		// link, so this preserves it either way).
		if project.State != models.ProjectStateApproved {
			updates["repo_link"] = reqFields.RepoLink
		}

		// The primary mentor is immutable once a project exists. Ownership of an
		// approved project therefore cannot be reassigned away from the mentor
		// whose project was approved. Secondary mentor remains editable.
		if secondaryMentor.ID != 0 {
			updates["secondary_mentor_id"] = secondaryMentor.ID
		}

		// Resubmission of a rejected project: drop the stale rejection remark
		// and return the project to the pending review state.
		if project.State == models.ProjectStateRejected {
			updates["state"] = models.ProjectStatePending
			updates["status_remark"] = ""
		}

		updateTx := tx.Table("projects").Where("id = ?", reqFields.Id).Updates(updates)
		if updateTx.Error != nil {
			if utils.IsUniqueViolation(updateTx.Error) {
				utils.LogWarnAndRespond(
					r,
					w,
					fmt.Sprintf("Error: Project `%s` already exists.", reqFields.RepoLink),
					http.StatusConflict,
				)
				return updateTx.Error
			}

			utils.LogErrAndRespond(r, w, updateTx.Error, "Error updating the project.", http.StatusInternalServerError)
			return updateTx.Error
		}

		return nil
	})

	if txErr != nil {
		// The response has already been written inside the transaction.
		return
	}

	utils.RespondWithHTTPMessage(r, w, http.StatusOK, "Project successfully updated.")
}
