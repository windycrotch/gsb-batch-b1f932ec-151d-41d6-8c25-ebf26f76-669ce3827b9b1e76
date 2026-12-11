package controllers

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/kossiitkgp/kwoc-backend/v2/middleware"
	"github.com/kossiitkgp/kwoc-backend/v2/models"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"

	"github.com/gorilla/mux"
	"gorm.io/gorm"
)

type Mentor struct {
	Name     string `json:"name"`
	Username string `json:"username"`
}
type Project struct {
	Id              uint     `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description"`
	Tags            []string `json:"tags"`
	RepoLink        string   `json:"repo_link"`
	CommChannel     string   `json:"comm_channel"`
	ReadmeLink      string   `json:"readme_link"`
	Mentor          Mentor   `json:"mentor"`
	SecondaryMentor Mentor   `json:"secondary_mentor"`
}

// projectPublicColumns are the columns loaded for the public list and the
// detail endpoint. It includes state/project_status even though they are not
// serialized into the response: the detail endpoint's in-memory visibility
// predicate needs them. newProject maps only the public fields, so the review
// state never leaks into the JSON response.
var projectPublicColumns = []string{
	"id", "name", "description", "tags", "repo_link",
	"comm_channel", "readme_link", "mentor_id", "secondary_mentor_id",
	"state", "project_status",
}

// projectIsPubliclyVisible reports whether a project may be seen by anyone.
// Only APPROVED projects are public. This single predicate is used by both the
// public list and the detail endpoint so their visibility can never diverge.
func projectIsPubliclyVisible(project *models.Project) bool {
	return project.State == models.ProjectStateApproved && project.ProjectStatus
}

func newMentor(dbMentor *models.Mentor) Mentor {
	return Mentor{
		Name:     dbMentor.Name,
		Username: dbMentor.Username,
	}
}
func newProject(dbProject *models.Project) Project {
	tags := make([]string, 0)
	if len(dbProject.Tags) != 0 {
		tags = strings.Split(dbProject.Tags, ",")
	}

	return Project{
		Id:              dbProject.ID,
		Name:            dbProject.Name,
		Description:     dbProject.Description,
		Tags:            tags,
		RepoLink:        dbProject.RepoLink,
		CommChannel:     dbProject.CommChannel,
		ReadmeLink:      dbProject.ReadmeLink,
		Mentor:          newMentor(&dbProject.Mentor),
		SecondaryMentor: newMentor(&dbProject.SecondaryMentor),
	}
}

// FetchAllProjects godoc
//
//	@Summary		Fetches all Projects
//	@Description	Fetches the public details for all the Projects
//	@Accept			plain
//	@Produce		json
//	@Success		200	{object}	[]Project	"Projects fetched successfully."
//	@Failure		500	{object}	utils.HTTPMessage	"Error fetching projects from the database."
//	@Router			/project/ [get]
func FetchAllProjects(w http.ResponseWriter, r *http.Request) {
	app := r.Context().Value(middleware.APP_CTX_KEY).(*middleware.App)
	db := app.Db

	var projects []models.Project

	tx := db.
		Table("projects").
		Preload("Mentor").
		Preload("SecondaryMentor").
		// Only approved projects are public. Filtering on both the state and
		// the legacy boolean keeps the list consistent even if a row's two
		// columns ever disagree.
		Where("state = ? AND project_status = ?", models.ProjectStateApproved, true).
		Select(projectPublicColumns).
		Find(&projects)

	if tx.Error != nil {
		utils.LogErrAndRespond(r, w, tx.Error, "Error fetching projects from the database.", http.StatusInternalServerError)
		return
	}

	var response []Project = make([]Project, 0)

	for _, project := range projects {
		response = append(response, newProject(&project))
	}

	utils.RespondWithJson(r, w, response)
}

// FetchProjectDetails godoc
//
//	@Summary		Fetches Project Details
//	@Description	Fetches all the details for the Project with the provided ID. Approved projects are readable by any logged-in user; a project that is not yet approved can only be read by its owner.
//	@Accept			plain
//	@Produce		json
//	@Param			id	path		int			true	"Project ID"
//	@Success		200	{object}	Project	            "Project fetched successfully."
//	@Failure		400	{object}	utils.HTTPMessage	"Project id not found."
//	@Failure		400	{object}	utils.HTTPMessage	"Error parsing project id."
//	@Failure		403	{object}	utils.HTTPMessage	"Project is not approved and can only be read by its owner."
//	@Failure		404	{object}	utils.HTTPMessage	"Project with id `id` does not exist."
//	@Failure		500	{object}	utils.HTTPMessage	"Error fetching project from the database."
//
//	@Security		JWT
//
//	@Router			/project/{id} [get]
func FetchProjectDetails(w http.ResponseWriter, r *http.Request) {
	reqParams := mux.Vars(r)

	if reqParams["id"] == "" {
		utils.LogWarnAndRespond(r, w, "Project id not found.", http.StatusBadRequest)
		return
	}

	project_id, err := strconv.Atoi(reqParams["id"])

	if err != nil {
		utils.LogErrAndRespond(r, w, err, "Error parsing project id.", http.StatusBadRequest)
		return
	}

	app := r.Context().Value(middleware.APP_CTX_KEY).(*middleware.App)
	db := app.Db

	login_username := r.Context().Value(middleware.LoginCtxKey(middleware.LOGIN_CTX_USERNAME_KEY)).(string)
	isAdmin := r.Context().Value(middleware.LOGIN_CTX_IS_ADMIN_KEY).(bool)

	project := models.Project{}
	tx := db.
		Table("projects").
		Preload("Mentor").
		Preload("SecondaryMentor").
		Where("id = ?", project_id).
		Select(projectPublicColumns).
		First(&project)

	if tx.Error != nil && tx.Error != gorm.ErrRecordNotFound {
		utils.LogErrAndRespond(r, w, tx.Error, "Error fetching project from the database.", http.StatusInternalServerError)
		return
	} else if tx.Error == gorm.ErrRecordNotFound {
		utils.LogWarnAndRespond(
			r,
			w,
			fmt.Sprintf("Project with id `%d` does not exist.", project_id),
			http.StatusNotFound,
		)
		return
	}

	isOwner := project.Mentor.Username == login_username

	// Visibility must match the public list: an unapproved project is never
	// publicly readable. Only its owner (or an admin) can open it before
	// approval. Approved projects are readable by any logged-in user.
	if !projectIsPubliclyVisible(&project) && !isOwner && !isAdmin {
		utils.LogWarnAndRespond(
			r,
			w,
			fmt.Sprintf("Error: Project with ID `%d` is not approved and can only be read by its owner.", project.ID),
			http.StatusForbidden,
		)
		return
	}

	response := newProject(&project)
	utils.RespondWithJson(r, w, response)
}
