package controllers_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/kossiitkgp/kwoc-backend/v2/controllers"
	"github.com/kossiitkgp/kwoc-backend/v2/models"
	"github.com/kossiitkgp/kwoc-backend/v2/utils"

	"gorm.io/gorm"
)

const testAdminUsername = "test-admin-user"

// withAdminEnv enables the network-free admin allow-list for the duration of
// the test and restores the previous value afterwards.
func withAdminEnv(t *testing.T) {
	t.Helper()
	previous, hadValue := os.LookupEnv("ADMIN_USERNAMES")
	os.Setenv("ADMIN_USERNAMES", testAdminUsername)
	t.Cleanup(func() {
		if hadValue {
			os.Setenv("ADMIN_USERNAMES", previous)
		} else {
			os.Unsetenv("ADMIN_USERNAMES")
		}
	})
}

func adminJwt(t *testing.T) string {
	t.Helper()
	jwt, err := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: testAdminUsername})
	if err != nil {
		t.Fatalf("could not generate admin jwt: %v", err)
	}
	return jwt
}

func createApproveRequest(id uint) *http.Request {
	req, _ := http.NewRequest("POST", fmt.Sprintf("/project/%d/approve/", id), nil)
	return req
}

func createRejectRequest(id uint, remark string) *http.Request {
	body, _ := json.Marshal(controllers.RejectProjectReqFields{StatusRemark: remark})
	req, _ := http.NewRequest("POST", fmt.Sprintf("/project/%d/reject/", id), bytes.NewReader(body))
	return req
}

func createUpdateRequest(fields *controllers.UpdateProjectReqFields) *http.Request {
	body, _ := json.Marshal(fields)
	req, _ := http.NewRequest("PUT", "/project/", bytes.NewReader(body))
	return req
}

// insertPendingProject inserts a project owned by the given mentor directly,
// in the PENDING state, and returns it.
func insertPendingProject(t *testing.T, db *gorm.DB, mentor models.Mentor) models.Project {
	t.Helper()
	proj := models.Project{
		Name:          fmt.Sprintf("chain-project-%d", rand.Int()),
		Description:   "state chain test project",
		Tags:          "go,test",
		RepoLink:      fmt.Sprintf("https://chain.example.com/%d", rand.Int()),
		CommChannel:   "channel",
		ReadmeLink:    "readme",
		ProjectStatus: false,
		State:         models.ProjectStatePending,
		MentorId:      int32(mentor.ID),
		Mentor:        mentor,
	}
	if err := db.Table("projects").Create(&proj).Error; err != nil {
		t.Fatalf("could not seed pending project: %v", err)
	}
	return proj
}

func fetchProjectRow(t *testing.T, db *gorm.DB, id uint) models.Project {
	t.Helper()
	var p models.Project
	if err := db.Table("projects").Where("id = ?", id).First(&p).Error; err != nil {
		t.Fatalf("could not reload project %d: %v", id, err)
	}
	return p
}

// Full lifecycle: pending -> rejected -> resubmitted (remark cleared, back to
// pending) -> approved -> frozen.
func TestProjectStateChainLifecycle(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()
	withAdminEnv(t)

	mentorUsername := getTestUsername()
	mentorJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: mentorUsername})
	mentor := models.Mentor{Username: mentorUsername, Name: "Chain Mentor"}
	if err := db.Table("mentors").Create(&mentor).Error; err != nil {
		t.Fatalf("seed mentor: %v", err)
	}

	proj := insertPendingProject(t, db, mentor)

	// 1. Reject with a remark.
	rejectReq := createRejectRequest(proj.ID, "Please fix the README.")
	rejectReq.Header.Add("Bearer", adminJwt(t))
	rejectRes := executeRequest(rejectReq, db)
	expectStatusCodeToBe(t, rejectRes, http.StatusOK)

	rejected := fetchProjectRow(t, db, proj.ID)
	if rejected.State != models.ProjectStateRejected {
		t.Fatalf("expected REJECTED state, got %s", rejected.State)
	}
	if rejected.ProjectStatus {
		t.Fatalf("rejected project must have project_status=false")
	}
	if rejected.StatusRemark != "Please fix the README." {
		t.Fatalf("rejection remark not stored, got %q", rejected.StatusRemark)
	}

	// 2. Mentor resubmits after fixing details. The stale remark must be
	//    cleared and the project must return to PENDING.
	resubmit := &controllers.UpdateProjectReqFields{
		Id:             proj.ID,
		Name:           rejected.Name,
		Description:    "Fixed description.",
		Tags:           []string{"go", "test", "fixed"},
		MentorUsername: mentorUsername,
		RepoLink:       rejected.RepoLink,
		CommChannel:    rejected.CommChannel,
		ReadmeLink:     rejected.ReadmeLink,
	}
	resubmitReq := createUpdateRequest(resubmit)
	resubmitReq.Header.Add("Bearer", mentorJwt)
	resubmitRes := executeRequest(resubmitReq, db)
	expectStatusCodeToBe(t, resubmitRes, http.StatusOK)

	resubmitted := fetchProjectRow(t, db, proj.ID)
	if resubmitted.State != models.ProjectStatePending {
		t.Fatalf("expected PENDING after resubmit, got %s", resubmitted.State)
	}
	if resubmitted.StatusRemark != "" {
		t.Fatalf("stale rejection remark must be cleared on resubmit, got %q", resubmitted.StatusRemark)
	}
	if resubmitted.ProjectStatus {
		t.Fatalf("resubmitted project must not be public yet")
	}

	// 3. Approve.
	approveReq := createApproveRequest(proj.ID)
	approveReq.Header.Add("Bearer", adminJwt(t))
	approveRes := executeRequest(approveReq, db)
	expectStatusCodeToBe(t, approveRes, http.StatusOK)

	approved := fetchProjectRow(t, db, proj.ID)
	if approved.State != models.ProjectStateApproved || !approved.ProjectStatus {
		t.Fatalf("expected APPROVED + project_status=true, got state=%s status=%v", approved.State, approved.ProjectStatus)
	}
	if approved.StatusRemark != "" {
		t.Fatalf("approved project must carry no remark, got %q", approved.StatusRemark)
	}

	// 4. Repo link change on an approved project is forbidden.
	frozenUpdate := *resubmit
	frozenUpdate.RepoLink = "https://must-not-be-stored.example.com"
	frozenReq := createUpdateRequest(&frozenUpdate)
	frozenReq.Header.Add("Bearer", mentorJwt)
	frozenRes := executeRequest(frozenReq, db)
	expectStatusCodeToBe(t, frozenRes, http.StatusForbidden)

	stillApproved := fetchProjectRow(t, db, proj.ID)
	if stillApproved.RepoLink != approved.RepoLink {
		t.Fatalf("approved repo link was changed: got %s want %s", stillApproved.RepoLink, approved.RepoLink)
	}
	if stillApproved.State != models.ProjectStateApproved {
		t.Fatalf("frozen update must not change state, got %s", stillApproved.State)
	}
}

// Re-approving or re-rejecting an already decided project must not change the
// stored conclusion.
func TestProjectDecisionIsFinal(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()
	withAdminEnv(t)

	mentor := models.Mentor{Username: getTestUsername(), Name: "Finality Mentor"}
	_ = db.Table("mentors").Create(&mentor)
	proj := insertPendingProject(t, db, mentor)
	adminToken := adminJwt(t)

	// First approval succeeds.
	firstApprove := createApproveRequest(proj.ID)
	firstApprove.Header.Add("Bearer", adminToken)
	expectStatusCodeToBe(t, executeRequest(firstApprove, db), http.StatusOK)

	// A second approval is rejected and changes nothing.
	secondApprove := createApproveRequest(proj.ID)
	secondApprove.Header.Add("Bearer", adminToken)
	expectStatusCodeToBe(t, executeRequest(secondApprove, db), http.StatusForbidden)

	// A reject against the already-approved project is also rejected.
	rejectReq := createRejectRequest(proj.ID, "too late")
	rejectReq.Header.Add("Bearer", adminToken)
	expectStatusCodeToBe(t, executeRequest(rejectReq, db), http.StatusForbidden)

	final := fetchProjectRow(t, db, proj.ID)
	if final.State != models.ProjectStateApproved || !final.ProjectStatus || final.StatusRemark != "" {
		t.Fatalf("decision was mutated by repeated review: %+v", final)
	}

	// A rejected project cannot be approved by a stale duplicate reject flow:
	// reject then attempt another reject.
	proj2 := insertPendingProject(t, db, mentor)
	firstReject := createRejectRequest(proj2.ID, "nope")
	firstReject.Header.Add("Bearer", adminToken)
	expectStatusCodeToBe(t, executeRequest(firstReject, db), http.StatusOK)

	secondReject := createRejectRequest(proj2.ID, "nope again")
	secondReject.Header.Add("Bearer", adminToken)
	expectStatusCodeToBe(t, executeRequest(secondReject, db), http.StatusForbidden)

	final2 := fetchProjectRow(t, db, proj2.ID)
	if final2.State != models.ProjectStateRejected || final2.StatusRemark != "nope" {
		t.Fatalf("first rejection conclusion was mutated: %+v", final2)
	}
}

// Non-admins cannot drive approval decisions.
func TestProjectApproveRejectsNonAdmin(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()
	withAdminEnv(t)

	mentorUsername := getTestUsername()
	mentorJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: mentorUsername})
	mentor := models.Mentor{Username: mentorUsername}
	_ = db.Table("mentors").Create(&mentor)
	proj := insertPendingProject(t, db, mentor)

	approveReq := createApproveRequest(proj.ID)
	approveReq.Header.Add("Bearer", mentorJwt)
	expectStatusCodeToBe(t, executeRequest(approveReq, db), http.StatusUnauthorized)

	rejectReq := createRejectRequest(proj.ID, "not allowed")
	rejectReq.Header.Add("Bearer", mentorJwt)
	expectStatusCodeToBe(t, executeRequest(rejectReq, db), http.StatusUnauthorized)

	unchanged := fetchProjectRow(t, db, proj.ID)
	if unchanged.State != models.ProjectStatePending {
		t.Fatalf("non-admin review changed state to %s", unchanged.State)
	}
}

// Public list and detail visibility must agree, and an unapproved project must
// never be readable through the detail endpoint by a non-owner.
func TestProjectPublicVisibilityConsistency(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()
	withAdminEnv(t)

	ownerUsername := getTestUsername()
	ownerJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: ownerUsername})
	owner := models.Mentor{Username: ownerUsername}
	_ = db.Table("mentors").Create(&owner)

	outsiderUsername := getTestUsername()
	outsiderJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: outsiderUsername})

	pendingProj := insertPendingProject(t, db, owner)
	approvedProj := insertPendingProject(t, db, owner)
	approvedProj.State = models.ProjectStateApproved
	approvedProj.ProjectStatus = true
	if err := db.Table("projects").Where("id = ?", approvedProj.ID).
		Updates(map[string]interface{}{"state": models.ProjectStateApproved, "project_status": true}).Error; err != nil {
		t.Fatalf("seed approved project: %v", err)
	}

	// Public list contains only the approved project.
	listRes := executeRequest(createFetchAllProjRequest(), db)
	expectStatusCodeToBe(t, listRes, http.StatusOK)
	var publicList []controllers.Project
	_ = json.NewDecoder(listRes.Body).Decode(&publicList)
	for _, p := range publicList {
		if p.Id == pendingProj.ID {
			t.Fatalf("pending project %d leaked into the public list", pendingProj.ID)
		}
	}
	foundApproved := false
	for _, p := range publicList {
		if p.Id == approvedProj.ID {
			foundApproved = true
		}
	}
	if !foundApproved {
		t.Fatalf("approved project %d missing from public list", approvedProj.ID)
	}

	// Outsider cannot read the pending project via the detail endpoint.
	outsiderDetail := createFetchProjDetailsRequest(pendingProj.ID)
	outsiderDetail.Header.Add("Bearer", outsiderJwt)
	expectStatusCodeToBe(t, executeRequest(outsiderDetail, db), http.StatusForbidden)

	// Owner can still read their own pending project.
	ownerDetail := createFetchProjDetailsRequest(pendingProj.ID)
	ownerDetail.Header.Add("Bearer", ownerJwt)
	expectStatusCodeToBe(t, executeRequest(ownerDetail, db), http.StatusOK)

	// Outsider can read the approved project via the detail endpoint, and the
	// returned fields match the public list entry.
	approvedDetail := createFetchProjDetailsRequest(approvedProj.ID)
	approvedDetail.Header.Add("Bearer", outsiderJwt)
	approvedDetailRes := executeRequest(approvedDetail, db)
	expectStatusCodeToBe(t, approvedDetailRes, http.StatusOK)
	var detailProject controllers.Project
	_ = json.NewDecoder(approvedDetailRes.Body).Decode(&detailProject)
	if detailProject.Id != approvedProj.ID || detailProject.RepoLink != approvedProj.RepoLink {
		t.Fatalf("detail fields do not match the approved project: %+v", detailProject)
	}
}

// Under 100 concurrent registrations of the same repo link exactly one live
// row may exist, with one success and the rest explicit conflicts.
func TestConcurrentRegistrationNoDuplicates(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()

	mentorUsername := getTestUsername()
	mentorJwt, _ := utils.GenerateLoginJwtString(utils.LoginJwtFields{Username: mentorUsername})
	_ = db.Table("mentors").Create(&models.Mentor{Username: mentorUsername})

	repoLink := fmt.Sprintf("https://concurrent.example.com/%d", rand.Int())
	const concurrency = 100

	var wg sync.WaitGroup
	var successCount, conflictCount, otherCount int64
	var mu sync.Mutex

	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			fields := &controllers.RegisterProjectReqFields{
				Name:           fmt.Sprintf("Concurrent %d", rand.Int()),
				Description:    "concurrent registration",
				Tags:           []string{"go"},
				MentorUsername: mentorUsername,
				RepoLink:       repoLink,
				CommChannel:    "channel",
				ReadmeLink:     "readme",
			}
			req := createProjctRegRequest(fields)
			req.Header.Add("Bearer", mentorJwt)
			res := executeRequest(req, db)

			mu.Lock()
			defer mu.Unlock()
			switch res.Code {
			case http.StatusOK:
				successCount++
			case http.StatusConflict:
				conflictCount++
			default:
				otherCount++
			}
		}()
	}
	wg.Wait()

	if successCount != 1 {
		t.Fatalf("expected exactly 1 successful registration, got %d", successCount)
	}
	if conflictCount != concurrency-1 {
		t.Fatalf("expected %d conflicts, got %d (other=%d)", concurrency-1, conflictCount, otherCount)
	}
	if otherCount != 0 {
		t.Fatalf("unexpected non-conflict error responses: %d", otherCount)
	}

	var liveRows int64
	if err := db.Table("projects").Where("repo_link = ? AND deleted_at IS NULL", repoLink).Count(&liveRows).Error; err != nil {
		t.Fatalf("counting live rows: %v", err)
	}
	if liveRows != 1 {
		t.Fatalf("expected exactly 1 live row for repo link, got %d", liveRows)
	}
}

// Concurrent approvals of the same project converge to exactly one approval.
func TestConcurrentApprovalConverges(t *testing.T) {
	db := setTestDB()
	defer unsetTestDB(db)

	setTestJwtSecretKey()
	defer unsetTestJwtSecretKey()
	withAdminEnv(t)

	mentor := models.Mentor{Username: getTestUsername()}
	_ = db.Table("mentors").Create(&mentor)
	proj := insertPendingProject(t, db, mentor)
	token := adminJwt(t)

	const concurrency = 50
	var wg sync.WaitGroup
	var okCount, forbiddenCount, otherCount int64
	var mu sync.Mutex

	wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go func() {
			defer wg.Done()
			req := createApproveRequest(proj.ID)
			req.Header.Add("Bearer", token)
			res := executeRequest(req, db)
			mu.Lock()
			defer mu.Unlock()
			switch res.Code {
			case http.StatusOK:
				okCount++
			case http.StatusForbidden:
				forbiddenCount++
			default:
				otherCount++
			}
		}()
	}
	wg.Wait()

	if okCount != 1 {
		t.Fatalf("expected exactly one successful approval, got %d", okCount)
	}
	if forbiddenCount != concurrency-1 {
		t.Fatalf("expected %d duplicate-approval rejections, got %d (other=%d)", concurrency-1, forbiddenCount, otherCount)
	}
	if otherCount != 0 {
		t.Fatalf("unexpected responses during concurrent approval: %d", otherCount)
	}

	final := fetchProjectRow(t, db, proj.ID)
	if final.State != models.ProjectStateApproved || !final.ProjectStatus {
		t.Fatalf("project did not converge to a single approved state: %+v", final)
	}
}
