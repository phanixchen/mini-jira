package main

import (
	"context"
	"crypto/rand"
	"embed"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/template/html/v3"
)

//go:embed views
var pages embed.FS

const port = "9001"
const baseURL = "http://localhost:" + port
const callbackPath = "/oauth/callback"
const callbackURL = baseURL + callbackPath
const sessionCookie = "mini_jira_session"
const drawerHeader = "X-Mini-Jira-Drawer"
const modalHeader = "X-Mini-Jira-Modal"
const standaloneHeader = "X-Mini-Jira-Standalone"
const boardHeader = "X-Mini-Jira-Board"

const (
	pageBoard  = "board"
	pageSearch = "search"
)

func isDrawerRequest(c fiber.Ctx) bool {
	return c.Get(drawerHeader) == "1"
}

func isBoardRequest(c fiber.Ctx) bool {
	return c.Get(boardHeader) == "1"
}

func wantsAsyncBoardShell(c fiber.Ctx) bool {
	return c.Query("sync") != "1" && strings.Contains(c.Get("Accept"), "text/html")
}

func isStandaloneRequest(c fiber.Ctx) bool {
	return c.Query("standalone") == "1" || c.Get(standaloneHeader) == "1" || c.FormValue("standalone") == "1"
}

func isModalRequest(c fiber.Ctx) bool {
	return c.Get(modalHeader) == "1"
}

func normalizeTab(raw string) string {
	if raw == pageSearch || raw == "/search" {
		return pageSearch
	}
	return pageBoard
}

func tabPath(tab string) string {
	if tab == pageSearch {
		return "/search"
	}
	return "/"
}

type scope struct {
	siteID    string
	projects  []project
	projectID string
	boards    []board
	boardID   int
}

type drawerView struct {
	SiteID                 string
	ProjectID              string
	Standalone             bool
	Issue                  *issueDetail
	CanEdit                bool
	EditSummary            bool
	EditDescription        bool
	EditAssignee           bool
	EditEpic               bool
	EditPriority           bool
	EditStoryPoints        bool
	EditLabels             bool
	CanClearSprints        bool
	HasRemovableSprint     bool
	CanManageLinks         bool
	EpicFieldID            string
	StoryPointsFieldID     string
	Priorities             []fieldOption
	Assignees              []assignableUser
	Epics                  []epicOption
	LinkOptions            []linkDirectionOption
	Transitions            []issueTransition
	TargetSprint           *sprint
	ScheduleDisabledReason string
	Input                  issueInput
	Dirty                  bool
	SavedMessage           string
	Error                  string
}

type pendingSwitch struct {
	Action      string
	FieldName   string
	TargetID    string
	TargetLabel string
}

const createOriginBoard = "board"

type pendingSprintRetry struct {
	SiteID     string
	ProjectID  string
	IssueKey   string
	IssueURL   string
	SprintID   int
	SprintName string
	Error      string
}

func (r *pendingSprintRetry) matches(siteID, projectID, issueKey string, sprintID int) bool {
	return r != nil && r.SiteID == siteID && r.ProjectID == projectID && r.IssueKey == issueKey && r.SprintID == sprintID
}

type session struct {
	state              string
	accountID          string
	token              string
	sites              []site
	scope              scope
	board              boardView
	search             searchView
	drawer             *drawerView
	pendingSwitch      *pendingSwitch
	pendingSprintRetry *pendingSprintRetry
	expires            time.Time
}

type sessions struct {
	sync.Mutex
	entries map[string]session
}

func (e session) expired(now time.Time) bool {
	return !e.expires.After(now)
}

func findSite(sites []site, id string) *site {
	for i := range sites {
		if sites[i].ID == id {
			return &sites[i]
		}
	}
	return nil
}

func findProject(projects []project, id string) *project {
	for i := range projects {
		if projects[i].ID == id {
			return &projects[i]
		}
	}
	return nil
}

func findBoard(boards []board, id int) *board {
	for i := range boards {
		if boards[i].ID == id {
			return &boards[i]
		}
	}
	return nil
}

func (e session) currentSite() *site       { return findSite(e.sites, e.scope.siteID) }
func (e session) currentProject() *project { return findProject(e.scope.projects, e.scope.projectID) }
func (e session) currentBoard() *board     { return findBoard(e.scope.boards, e.scope.boardID) }

func (e *session) clearViews() {
	e.board = boardView{}
	e.search = searchView{}
	e.drawer = nil
	e.pendingSwitch = nil
	e.pendingSprintRetry = nil
}

func (e session) activeBoardScope() (*site, *project, *board, bool) {
	s, pr, b := e.currentSite(), e.currentProject(), e.currentBoard()
	return s, pr, b, s != nil && pr != nil && b != nil
}

func (s *sessions) issue(c fiber.Ctx, entry session, name, path string) {
	key := rand.Text()
	s.Lock()
	now := time.Now()
	for k, v := range s.entries {
		if v.expired(now) {
			delete(s.entries, k)
		}
	}
	s.entries[key] = entry
	s.Unlock()
	c.Cookie(&fiber.Cookie{Name: name, Value: key, HTTPOnly: true, SameSite: "Lax", Path: path, Expires: entry.expires})
}

func (s *sessions) current(key string) session {
	s.Lock()
	defer s.Unlock()
	e := s.entries[key]
	if e.expired(time.Now()) {
		delete(s.entries, key)
		return session{}
	}
	return e
}

func (s *sessions) update(key string, fn func(*session)) bool {
	s.Lock()
	defer s.Unlock()
	e, ok := s.entries[key]
	if !ok || e.expired(time.Now()) {
		delete(s.entries, key)
		return false
	}
	fn(&e)
	s.entries[key] = e
	return true
}

func (s *sessions) consume(key, state string) bool {
	s.Lock()
	defer s.Unlock()
	e, ok := s.entries[key]
	if !ok || state == "" || e.state != state || e.expired(time.Now()) {
		return false
	}
	delete(s.entries, key)
	return true
}

type issueInput struct {
	Summary     string
	Description string
	Assignee    string
	Epic        string
	Priority    string
	StoryPoints string
}

type createFormView struct {
	SiteID                 string
	ProjectID              string
	ProjectName            string
	ReturnTo               string
	ReadOnly               bool
	IssueTypes             []issueType
	SelectedIssueType      string
	HasSummary             bool
	SummaryRequired        bool
	HasDescription         bool
	DescriptionRequired    bool
	HasAssignee            bool
	AssigneeRequired       bool
	HasPriority            bool
	PriorityRequired       bool
	PriorityOnCreateScreen bool
	PriorityWarning        string
	HasStoryPoints         bool
	StoryPointsRequired    bool
	StoryPointsFieldID     string
	Priorities             []fieldOption
	Assignees              []assignableUser
	SpecialRequiredFields  []string
	JiraCreateURL          string
	Input                  issueInput
	CreateFrom             string
	TargetSprint           *sprint
	AddToSprint            bool
	CreatedSprintName      string
	PendingRetry           *pendingSprintRetry
	Error                  string
	CreatedKey             string
	CreatedURL             string
}

type boardColumn struct {
	Status string
	Cards  []boardCard
}

type boardView struct {
	SiteID    string
	ProjectID string
	BoardID   int
	Sprints   []sprint
	SprintID  int
	Columns   []boardColumn
	Assignees []string
	Error     string
	Loaded    bool
}

func (b boardView) matches(sc scope) bool {
	return b.Loaded && b.SiteID == sc.siteID && b.ProjectID == sc.projectID && b.BoardID == sc.boardID
}

func findSprint(sprints []sprint, id int) *sprint {
	for i := range sprints {
		if sprints[i].ID == id {
			return &sprints[i]
		}
	}
	return nil
}

func (b boardView) currentSprint() *sprint {
	return findSprint(b.Sprints, b.SprintID)
}

func groupCardsByStatus(cards []boardCard) []boardColumn {
	var cols []boardColumn
	index := make(map[string]int)
	for _, card := range cards {
		i, ok := index[card.Status]
		if !ok {
			i = len(cols)
			index[card.Status] = i
			cols = append(cols, boardColumn{Status: card.Status})
		}
		cols[i].Cards = append(cols[i].Cards, card)
	}
	return cols
}

func uniqueCardAssignees(cards []boardCard) []string {
	seen := make(map[string]struct{})
	var out []string
	for _, card := range cards {
		name := card.Assignee
		if name == "" {
			continue
		}
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func groupCardsByColumns(cards []boardCard, colConfigs []boardColumnConfig) []boardColumn {
	if len(colConfigs) == 0 {
		return groupCardsByStatus(cards)
	}
	cols := make([]boardColumn, 0, len(colConfigs))
	byStatusID := make(map[string]int)
	byName := make(map[string]int)
	for _, cfg := range colConfigs {
		idx := len(cols)
		cols = append(cols, boardColumn{Status: cfg.Name})
		byName[strings.ToLower(cfg.Name)] = idx
		for _, sid := range cfg.StatusIDs {
			byStatusID[sid] = idx
		}
	}
	for _, card := range cards {
		if card.StatusID != "" {
			if idx, ok := byStatusID[card.StatusID]; ok {
				cols[idx].Cards = append(cols[idx].Cards, card)
				continue
			}
		}
		if idx, ok := byName[strings.ToLower(card.Status)]; ok {
			cols[idx].Cards = append(cols[idx].Cards, card)
			continue
		}
		idx := len(cols)
		cols = append(cols, boardColumn{Status: card.Status, Cards: []boardCard{card}})
		byName[strings.ToLower(card.Status)] = idx
	}
	return cols
}

func fetchSprintCards(ctx context.Context, p provider, token string, curSite *site, curProj *project, curBoard *board, bv *boardView, sprintID int) error {
	cards, colConfigs, err := p.sprintBoardCards(ctx, token, sprintQuery{
		siteID:    curSite.ID,
		siteURL:   curSite.URL,
		projectID: curProj.ID,
		boardID:   curBoard.ID,
		sprintID:  sprintID,
	})
	if err != nil {
		return err
	}
	bv.SprintID = sprintID
	bv.Columns = groupCardsByColumns(cards, colConfigs)
	bv.Assignees = uniqueCardAssignees(cards)
	bv.Error = ""
	bv.Loaded = true
	return nil
}

func loadBoard(ctx context.Context, p provider, entry session, preferredSprintID int) (boardView, error) {
	curSite, curProj, curBoard, ok := entry.activeBoardScope()
	if !ok {
		return boardView{}, nil
	}
	bv := boardView{
		SiteID:    curSite.ID,
		ProjectID: curProj.ID,
		BoardID:   curBoard.ID,
	}
	sprints, err := p.activeSprints(ctx, entry.token, curSite.ID, curBoard.ID)
	if err != nil {
		bv.Error = "無法取得進行中的 Sprint 清單。"
		return bv, err
	}
	bv.Sprints = sprints
	bv.Loaded = true
	if len(sprints) == 0 {
		return bv, nil
	}
	targetSprintID := 0
	if len(sprints) == 1 {
		targetSprintID = sprints[0].ID
	} else if findSprint(sprints, preferredSprintID) != nil {
		targetSprintID = preferredSprintID
	}
	if targetSprintID == 0 {
		return bv, nil
	}
	if err := fetchSprintCards(ctx, p, entry.token, curSite, curProj, curBoard, &bv, targetSprintID); err != nil {
		log.Printf("sprintBoardCards failed (site=%s project=%s board=%d sprint=%d): %v", curSite.ID, curProj.ID, curBoard.ID, targetSprintID, err)
		bv.Error = "無法取得看板卡片資料。"
		return bv, err
	}
	return bv, nil
}

const (
	searchModeJQL    = "jql"
	searchModeFilter = "filter"
)

type searchInput struct {
	mode          string
	jql           string
	filterID      string
	nextPageToken string
	appendRows    bool
}

type searchView struct {
	SiteID          string
	ProjectID       string
	BoardID         int
	FiltersLoaded   bool
	FiltersError    string
	Filters         []savedFilter
	AssigneesLoaded bool
	Assignees       []assignableUser
	Shortcuts       []queryShortcut
	Mode          string
	JQL           string
	ResolvedJQL   string
	FilterID      string
	FilterName    string
	Rows          []searchRow
	NextPageToken string
	HasMore       bool
	Searched      bool
	Error         string
}

func (sv searchView) matches(sc scope) bool {
	return sv.SiteID == sc.siteID && sv.ProjectID == sc.projectID && sv.BoardID == sc.boardID
}

func (sv *searchView) clearResults() {
	sv.Rows = nil
	sv.ResolvedJQL = ""
	sv.FilterName = ""
	sv.NextPageToken = ""
	sv.HasMore = false
	sv.Searched = false
}

func ensureSearchView(ctx context.Context, p provider, entry session) searchView {
	curSite, curProj, curBoard, ok := entry.activeBoardScope()
	if !ok {
		return searchView{}
	}
	sv := entry.search
	if !sv.matches(entry.scope) {
		sv = searchView{
			SiteID:    curSite.ID,
			ProjectID: curProj.ID,
			BoardID:   curBoard.ID,
		}
	}
	var wg sync.WaitGroup
	if !sv.FiltersLoaded {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if filters, err := p.myFilters(ctx, entry.token, curSite.ID); err == nil {
				sv.Filters = filters
				sv.FiltersError = ""
				sv.FiltersLoaded = true
			} else {
				sv.FiltersError = "無法載入已存 Filter 清單。"
			}
		}()
	}
	if !sv.AssigneesLoaded && curProj.Key != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if users, err := p.assignableUsers(ctx, entry.token, curSite.ID, curProj.Key); err == nil {
				sv.Assignees = users
				sv.AssigneesLoaded = true
			}
		}()
	}
	wg.Wait()
	return sv
}

func classifySearchError(err error) (int, string) {
	var je jiraError
	if errors.As(err, &je) {
		switch je.StatusCode {
		case 400:
			return 400, "查詢條件無效：" + je.Message
		case 403:
			return 403, "無法讀取查詢結果：" + je.Message
		default:
			return 502, "無法讀取查詢結果：" + je.Message
		}
	}
	return 502, "無法讀取查詢結果：無法連線至 Jira。"
}

func executeSearch(ctx context.Context, p provider, entry session, sv searchView, in searchInput) (searchView, int, error) {
	curSite, curProj, _, ok := entry.activeBoardScope()
	if !ok {
		return sv, 400, errors.New("請先選擇站台、專案與 Board。")
	}
	mode := in.mode
	if mode != searchModeFilter {
		mode = searchModeJQL
	}
	rawJQL := in.jql
	filterName := sv.FilterName
	if in.appendRows {
		rawJQL = sv.ResolvedJQL
	} else if mode == searchModeFilter {
		if strings.TrimSpace(in.filterID) == "" {
			sv.Mode = searchModeFilter
			sv.FilterID = ""
			sv.clearResults()
			sv.Error = "查詢條件無效：請選擇已存 Filter。"
			return sv, 400, errors.New(sv.Error)
		}
		f, err := p.filterByID(ctx, entry.token, curSite.ID, in.filterID)
		if err != nil {
			status, msg := classifySearchError(err)
			sv.Mode = searchModeFilter
			sv.FilterID = in.filterID
			sv.clearResults()
			sv.Error = msg
			return sv, status, err
		}
		rawJQL = f.JQL
		filterName = f.Name
	} else {
		filterName = ""
	}
	page, err := p.searchIssues(ctx, entry.token, searchRequest{
		siteID:        curSite.ID,
		siteURL:       curSite.URL,
		projectID:     curProj.ID,
		rawJQL:        rawJQL,
		nextPageToken: in.nextPageToken,
	})
	displayJQL := in.jql
	if mode == searchModeFilter {
		displayJQL = rawJQL
	}
	if err != nil {
		status, msg := classifySearchError(err)
		sv.Mode = mode
		sv.JQL = displayJQL
		sv.FilterID = in.filterID
		if !in.appendRows {
			sv.clearResults()
		}
		sv.Error = msg
		return sv, status, err
	}
	sv.Mode = mode
	sv.JQL = displayJQL
	sv.ResolvedJQL = rawJQL
	sv.FilterID = in.filterID
	sv.FilterName = filterName
	if in.appendRows {
		sv.Rows = append(append([]searchRow(nil), sv.Rows...), page.Rows...)
	} else {
		sv.Rows = page.Rows
	}
	sv.NextPageToken = page.NextPageToken
	sv.HasMore = !page.IsLast && page.NextPageToken != ""
	sv.Searched = true
	sv.Error = ""
	return sv, 200, nil
}

func issueInputFromDetail(d *issueDetail) issueInput {
	if d == nil {
		return issueInput{}
	}
	return issueInput{
		Summary:     d.Summary,
		Description: d.Description,
		Assignee:    d.AssigneeID,
		Epic:        d.EpicKey,
		Priority:    d.PriorityID,
		StoryPoints: d.Points,
	}
}

func jiraWriteError(err error, prefix, fallback string) (int, string) {
	var je jiraError
	if errors.As(err, &je) {
		status := 502
		if je.StatusCode == 400 || je.StatusCode == 403 {
			status = je.StatusCode
		}
		return status, prefix + je.Message
	}
	return 502, fallback
}

func resolveTargetSprint(entry session) *sprint {
	if _, _, _, ok := entry.activeBoardScope(); !ok || !entry.board.matches(entry.scope) {
		return nil
	}
	if sp := entry.board.currentSprint(); sp != nil {
		copied := *sp
		return &copied
	}
	if len(entry.board.Sprints) == 1 {
		copied := entry.board.Sprints[0]
		return &copied
	}
	return nil
}

func hasRemovableSprint(sprints []issueSprint) bool {
	for _, sp := range sprints {
		if !strings.EqualFold(sp.State, "closed") {
			return true
		}
	}
	return false
}

func populateDrawerTargetSprint(entry session, curSite *site, dv *drawerView) {
	if dv == nil || dv.Issue == nil {
		return
	}
	dv.TargetSprint = nil
	dv.ScheduleDisabledReason = ""
	if curSite == nil || !slices.Contains(curSite.Scopes, jiraWriteScope) {
		dv.ScheduleDisabledReason = "目前站台未授權寫入權限，無法加入 Sprint。"
		return
	}
	if _, _, _, ok := entry.activeBoardScope(); !ok {
		dv.ScheduleDisabledReason = "請先選擇 Board 後再排入 Sprint。"
		return
	}
	if !entry.board.matches(entry.scope) {
		dv.ScheduleDisabledReason = "尚未載入看板的進行中 Sprint。"
		return
	}
	if len(entry.board.Sprints) == 0 {
		dv.ScheduleDisabledReason = "目前沒有進行中的 Sprint，無法加入 Sprint。"
		return
	}
	if sp := resolveTargetSprint(entry); sp != nil {
		dv.TargetSprint = sp
		return
	}
	dv.ScheduleDisabledReason = "目前有多個進行中的 Sprint，請先在看板選擇目標 Sprint。"
}

func populateDrawerActions(ctx context.Context, p provider, entry session, curSite *site, curProj *project, dv *drawerView) {
	if dv == nil || dv.Issue == nil {
		return
	}
	dv.SiteID = curSite.ID
	dv.ProjectID = curProj.ID
	dv.Input = issueInputFromDetail(dv.Issue)
	populateDrawerTargetSprint(entry, curSite, dv)
	if !slices.Contains(curSite.Scopes, jiraWriteScope) {
		return
	}
	dv.CanClearSprints = true
	dv.HasRemovableSprint = hasRemovableSprint(dv.Issue.Sprints)
	var transitions []issueTransition
	var linkOpts []linkDirectionOption
	var meta map[string]editFieldMeta
	var metaErr error
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		if t, err := p.issueTransitions(ctx, entry.token, curSite.ID, dv.Issue.Key); err == nil {
			transitions = t
		}
	}()
	go func() {
		defer wg.Done()
		if opts, err := p.issueLinkTypes(ctx, entry.token, curSite.ID); err == nil && len(opts) > 0 {
			linkOpts = opts
		}
	}()
	go func() {
		defer wg.Done()
		meta, metaErr = p.editFields(ctx, entry.token, curSite.ID, dv.Issue.Key)
	}()
	wg.Wait()
	dv.Transitions = transitions
	if len(linkOpts) > 0 {
		dv.LinkOptions = linkOpts
		dv.CanManageLinks = true
	}
	if metaErr != nil || len(meta) == 0 {
		return
	}
	for id, f := range meta {
		switch {
		case id == "summary" || f.Schema.System == "summary":
			dv.EditSummary = true
		case id == "description" || f.Schema.System == "description":
			if !dv.Issue.HasRichFormat {
				dv.EditDescription = true
			}
		case id == "assignee" || f.Schema.System == "assignee":
			dv.EditAssignee = true
		case id == "parent" || f.Schema.System == "parent":
			dv.EditEpic = true
			dv.EpicFieldID = "parent"
		case f.Schema.Custom == "com.pyxis.greenhopper.jira:gh-epic-link":
			if dv.EpicFieldID == "" {
				dv.EditEpic = true
				dv.EpicFieldID = id
			}
		case id == "labels" || f.Schema.System == "labels":
			dv.EditLabels = true
		case id == "priority" || f.Schema.System == "priority":
			dv.EditPriority = true
			dv.Priorities = f.options()
		case f.Schema.Type == "number" && (strings.EqualFold(f.Name, "Story Points") || strings.EqualFold(f.Name, "Story point estimate") || id == dv.Issue.PointsFieldID):
			dv.EditStoryPoints = true
			dv.StoryPointsFieldID = id
		}
	}
	var epicOpts []epicOption
	var users []assignableUser
	var usersErr error
	var optWG sync.WaitGroup
	if dv.EditEpic {
		optWG.Add(1)
		go func() {
			defer optWG.Done()
			if epics, err := p.projectEpics(ctx, entry.token, curSite.ID, curProj.ID); err == nil {
				epicOpts = epics
			}
		}()
	}
	if dv.EditAssignee && curProj.Key != "" {
		optWG.Add(1)
		go func() {
			defer optWG.Done()
			users, usersErr = p.assignableUsers(ctx, entry.token, curSite.ID, curProj.Key)
		}()
	}
	optWG.Wait()
	if dv.EditEpic {
		if dv.Issue.EpicKey != "" {
			found := false
			for _, ep := range epicOpts {
				if ep.Key == dv.Issue.EpicKey {
					found = true
					break
				}
			}
			if !found {
				summary := strings.TrimSpace(strings.TrimPrefix(dv.Issue.Epic, dv.Issue.EpicKey))
				epicOpts = append([]epicOption{{Key: dv.Issue.EpicKey, Summary: summary}}, epicOpts...)
			}
		}
		dv.Epics = epicOpts
	}
	if dv.EditAssignee {
		if curProj.Key == "" || usersErr != nil {
			dv.EditAssignee = false
		} else {
			if dv.Issue.AssigneeID != "" {
				found := false
				for _, u := range users {
					if u.AccountID == dv.Issue.AssigneeID {
						found = true
						break
					}
				}
				if !found {
					users = append([]assignableUser{{AccountID: dv.Issue.AssigneeID, DisplayName: dv.Issue.Assignee}}, users...)
				}
			}
			dv.Assignees = users
		}
	}
	dv.CanEdit = dv.EditSummary || dv.EditDescription || dv.EditAssignee || dv.EditEpic || dv.EditPriority || dv.EditStoryPoints
}

func updateSearchRowInPlace(rows []searchRow, detail *issueDetail) []searchRow {
	if detail == nil || len(rows) == 0 {
		return rows
	}
	updated := append([]searchRow(nil), rows...)
	for i := range updated {
		if updated[i].Key == detail.Key {
			updated[i].Summary = detail.Summary
			updated[i].Status = detail.Status
			updated[i].Assignee = detail.Assignee
			updated[i].AssigneeID = detail.AssigneeID
			updated[i].EpicKey = detail.EpicKey
			updated[i].Epic = detail.Epic
			updated[i].Sprint = detail.Sprint
			break
		}
	}
	return updated
}

func updateBoardCardInPlace(bv boardView, detail *issueDetail) boardView {
	if detail == nil || len(bv.Columns) == 0 {
		return bv
	}
	foundCol, foundIdx := -1, -1
	for ci := range bv.Columns {
		for ki := range bv.Columns[ci].Cards {
			if bv.Columns[ci].Cards[ki].Key == detail.Key {
				foundCol, foundIdx = ci, ki
				break
			}
		}
		if foundCol >= 0 {
			break
		}
	}
	if foundCol < 0 {
		return bv
	}
	cols := make([]boardColumn, len(bv.Columns))
	for i := range bv.Columns {
		cols[i] = boardColumn{
			Status: bv.Columns[i].Status,
			Cards:  append([]boardCard(nil), bv.Columns[i].Cards...),
		}
	}
	card := cols[foundCol].Cards[foundIdx]
	card.Summary = detail.Summary
	card.Assignee = detail.Assignee
	card.AssigneeID = detail.AssigneeID
	card.EpicKey = detail.EpicKey
	card.Epic = detail.Epic
	card.Points = detail.Points
	card.Status = detail.Status
	targetCol := foundCol
	for ci := range cols {
		if strings.EqualFold(cols[ci].Status, detail.Status) {
			targetCol = ci
			break
		}
	}
	if targetCol == foundCol {
		cols[foundCol].Cards[foundIdx] = card
	} else {
		cols[foundCol].Cards = append(cols[foundCol].Cards[:foundIdx], cols[foundCol].Cards[foundIdx+1:]...)
		cols[targetCol].Cards = append(cols[targetCol].Cards, card)
	}
	bv.Columns = cols
	var allCards []boardCard
	for _, col := range cols {
		allCards = append(allCards, col.Cards...)
	}
	bv.Assignees = uniqueCardAssignees(allCards)
	return bv
}

func homeData(entry session, activeTab, message string, createForm *createFormView, createModalOpen bool) fiber.Map {
	activeTab = normalizeTab(activeTab)
	var board *boardView
	var currentSprint *sprint
	var search *searchView
	boardPending := false
	if _, _, _, ok := entry.activeBoardScope(); ok {
		if activeTab == pageBoard {
			if entry.board.matches(entry.scope) {
				b := entry.board
				board = &b
				currentSprint = b.currentSprint()
			} else {
				boardPending = true
			}
		} else {
			s := entry.search
			search = &s
		}
	}
	var drawer *drawerView
	if entry.drawer != nil {
		copied := *entry.drawer
		populateDrawerTargetSprint(entry, entry.currentSite(), &copied)
		drawer = &copied
	}
	return fiber.Map{
		"ActiveTab":       activeTab,
		"Message":         message,
		"SignedIn":        entry.token != "",
		"Sites":           entry.sites,
		"CurrentSite":     entry.currentSite(),
		"Projects":        entry.scope.projects,
		"CurrentProject":  entry.currentProject(),
		"Boards":          entry.scope.boards,
		"CurrentBoard":    entry.currentBoard(),
		"Board":           board,
		"BoardPending":    boardPending,
		"CurrentSprint":   currentSprint,
		"Search":          search,
		"Drawer":          drawer,
		"PendingSwitch":   entry.pendingSwitch,
		"CreateForm":      createForm,
		"CreateModalOpen": createModalOpen && createForm != nil,
	}
}

func isStoryPointsField(f createFieldMeta) bool {
	if f.Schema.Type != "number" {
		return false
	}
	return strings.EqualFold(f.Name, "Story Points") || strings.EqualFold(f.Name, "Story point estimate")
}

func applyCreateMeta(form *createFormView, fields []createFieldMeta) {
	for _, f := range fields {
		switch {
		case f.FieldID == "summary" || f.Schema.System == "summary":
			form.HasSummary = true
			form.SummaryRequired = f.Required
		case f.FieldID == "description" || f.Schema.System == "description":
			form.HasDescription = true
			form.DescriptionRequired = f.Required && !f.HasDefaultValue
		case f.FieldID == "assignee" || f.Schema.System == "assignee":
			form.HasAssignee = true
			form.AssigneeRequired = f.Required && !f.HasDefaultValue
		case f.FieldID == "priority" || f.Schema.System == "priority":
			form.HasPriority = true
			form.PriorityOnCreateScreen = true
			form.PriorityRequired = f.Required && !f.HasDefaultValue
			form.Priorities = f.options()
		case isStoryPointsField(f) && form.StoryPointsFieldID == "":
			form.HasStoryPoints = true
			form.StoryPointsRequired = f.Required && !f.HasDefaultValue
			form.StoryPointsFieldID = f.FieldID
		case f.FieldID == "project" || f.FieldID == "issuetype":
		default:
			if f.Required && !f.HasDefaultValue {
				name := f.Name
				if name == "" {
					name = f.FieldID
				}
				form.SpecialRequiredFields = append(form.SpecialRequiredFields, name)
			}
		}
	}
}

func jiraURL(siteURL, path string) string {
	base := strings.TrimRight(siteURL, "/")
	if base == "" {
		return ""
	}
	return base + path
}

func loadCreateForm(ctx context.Context, p provider, entry session, requestedIssueType string) *createFormView {
	return loadCreateFormFrom(ctx, p, entry, requestedIssueType, "")
}

func loadCreateFormFrom(ctx context.Context, p provider, entry session, requestedIssueType, createFrom string) *createFormView {
	curSite := entry.currentSite()
	curProj := entry.currentProject()
	if curSite == nil || curProj == nil {
		return nil
	}
	targetSprint := resolveTargetSprint(entry)
	form := &createFormView{
		SiteID:        curSite.ID,
		ProjectID:     curProj.ID,
		ProjectName:   curProj.Name,
		JiraCreateURL: jiraURL(curSite.URL, "/secure/CreateIssue!default.jspa"),
		CreateFrom:    createFrom,
		TargetSprint:  targetSprint,
		AddToSprint:   createFrom == createOriginBoard && targetSprint != nil,
		PendingRetry:  entry.pendingSprintRetry,
	}
	if !slices.Contains(curSite.Scopes, jiraWriteScope) {
		form.ReadOnly = true
		form.Error = "目前站台未授權寫入權限（write:jira-work），無法建立 issue。"
		return form
	}
	types, err := p.issueTypes(ctx, entry.token, curSite.ID, curProj.ID)
	if err != nil {
		form.Error = "無法載入此專案的票種設定。"
		return form
	}
	form.IssueTypes = types
	if len(types) == 0 {
		return form
	}
	selected := types[0].ID
	if requestedIssueType != "" {
		for _, it := range types {
			if it.ID == requestedIssueType {
				selected = it.ID
				break
			}
		}
	}
	form.SelectedIssueType = selected
	fields, err := p.createFields(ctx, entry.token, curSite.ID, curProj.ID, selected)
	if err != nil {
		form.Error = "無法載入該票種的欄位設定。"
		return form
	}
	applyCreateMeta(form, fields)
	if !form.HasPriority || len(form.Priorities) == 0 {
		if opts, err := p.priorities(ctx, entry.token, curSite.ID); err == nil && len(opts) > 0 {
			form.HasPriority = true
			form.Priorities = opts
		}
	}
	if form.HasAssignee && curProj.Key != "" {
		if users, err := p.assignableUsers(ctx, entry.token, curSite.ID, curProj.Key); err == nil {
			form.Assignees = users
		}
	}
	return form
}

func restoreProjectScope(ctx context.Context, p provider, prefs *prefStore, accountID, token, siteID, projectID string) ([]board, int, error) {
	boards, err := p.boards(ctx, token, siteID, projectID)
	if err != nil {
		return nil, 0, err
	}
	saved, err := prefs.load(accountID)
	if err != nil {
		return boards, 0, nil
	}
	boardID := saved.Sites[siteID].Boards[projectID]
	if findBoard(boards, boardID) == nil {
		boardID = 0
	}
	return boards, boardID, nil
}

func restoreSiteScope(ctx context.Context, p provider, prefs *prefStore, accountID, token, siteID string) (scope, error, error) {
	projects, err := p.projects(ctx, token, siteID)
	if err != nil {
		return scope{}, nil, err
	}
	sc := scope{siteID: siteID, projects: projects}
	saved, err := prefs.load(accountID)
	if err != nil {
		return sc, nil, nil
	}
	sp := saved.Sites[siteID]
	if sp.LastProjectID == "" || findProject(projects, sp.LastProjectID) == nil {
		return sc, nil, nil
	}
	sc.projectID = sp.LastProjectID
	boards, boardID, boardErr := restoreProjectScope(ctx, p, prefs, accountID, token, siteID, sc.projectID)
	if boardErr != nil {
		return sc, boardErr, nil
	}
	sc.boards = boards
	sc.boardID = boardID
	return sc, nil, nil
}

func newViewsEngine() *html.Engine {
	if os.Getenv("DEV_RELOAD") == "1" {
		engine := html.New("./views", ".html")
		engine.Reload(true)
		return engine
	}
	views, err := fs.Sub(pages, "views")
	if err != nil {
		panic(err)
	}
	return html.NewFileSystem(http.FS(views), ".html")
}

func newApp(p provider, dataDir string) *fiber.App {
	app := fiber.New(fiber.Config{
		Views:     newViewsEngine(),
		Immutable: true,
	})
	store := sessions{entries: make(map[string]session)}
	prefs := &prefStore{dataDir: dataDir}
	shortcuts := &shortcutStore{dataDir: dataDir}
	renderPage := func(c fiber.Ctx, status int, tab string, entry session, message string, form *createFormView, modalOpen bool) error {
		tab = normalizeTab(tab)
		if form != nil && form.ReturnTo == "" {
			form.ReturnTo = tab
		}
		if tab == pageSearch {
			if curSite, curProj, _, ok := entry.activeBoardScope(); ok {
				if list, err := shortcuts.list(shortcutScope{entry.accountID, curSite.ID, curProj.ID}); err == nil {
					entry.search.Shortcuts = list
				}
			}
		}
		return c.Status(status).Render("home", homeData(entry, tab, message, form, modalOpen))
	}
	renderHome := func(c fiber.Ctx, status int, entry session, message string, form *createFormView) error {
		return renderPage(c, status, pageBoard, entry, message, form, false)
	}
	renderSearch := func(c fiber.Ctx, status int, entry session, message string, form *createFormView) error {
		return renderPage(c, status, pageSearch, entry, message, form, false)
	}
	renderCreateView := func(c fiber.Ctx, status int, tab string, entry session, message string, form *createFormView) error {
		tab = normalizeTab(tab)
		if form != nil && form.ReturnTo == "" {
			form.ReturnTo = tab
		}
		if isModalRequest(c) {
			if form == nil {
				form = &createFormView{Error: message}
			} else if message != "" && form.Error == "" {
				form.Error = message
			}
			return c.Status(status).Render("create_modal", form)
		}
		return renderPage(c, status, tab, entry, message, form, form != nil)
	}
	ensureScopeViews := func(c fiber.Ctx, key string, entry session, needSearch bool) session {
		if _, _, _, ok := entry.activeBoardScope(); entry.token != "" && ok {
			changed := false
			if !entry.board.matches(entry.scope) {
				entry.board, _ = loadBoard(c.Context(), p, entry, 0)
				changed = true
			}
			if needSearch && (!entry.search.matches(entry.scope) || !entry.search.FiltersLoaded) {
				entry.search = ensureSearchView(c.Context(), p, entry)
				changed = true
			}
			if changed {
				b, sv := entry.board, entry.search
				store.update(key, func(e *session) {
					e.board = b
					e.search = sv
				})
			}
		}
		return entry
	}
	app.Use(func(c fiber.Ctx) error {
		c.Set("Cache-Control", "no-store")
		c.Set("Referrer-Policy", "no-referrer")
		return c.Next()
	})
	handleTabPage := func(tab string) fiber.Handler {
		return func(c fiber.Ctx) error {
			key := c.Cookies(sessionCookie)
			entry := store.current(key)
			if tab == pageBoard && wantsAsyncBoardShell(c) && !entry.board.matches(entry.scope) {
				// Return instant shell with loading spinner; browser fetches /board/content asynchronously
			} else {
				entry = ensureScopeViews(c, key, entry, tab == pageSearch)
			}
			openModal := c.Query("create") == "1" || c.Query("create_from") != "" || c.Query("issue_type") != "" || entry.pendingSprintRetry != nil
			var form *createFormView
			if openModal {
				form = loadCreateFormFrom(c.Context(), p, entry, c.Query("issue_type"), c.Query("create_from"))
			}
			return renderPage(c, 200, tab, entry, "", form, openModal && form != nil)
		}
	}
	app.Get("/", handleTabPage(pageBoard))
	app.Get("/board", handleTabPage(pageBoard))
	app.Get("/board/content", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Status(401).SendString(`<p class="notice notice-err" role="alert">登入已過期，請重新整理並登入。</p>`)
		}
		if _, _, _, ok := entry.activeBoardScope(); !ok {
			return c.Status(200).SendString("")
		}
		if !entry.board.matches(entry.scope) {
			bv, _ := loadBoard(c.Context(), p, entry, 0)
			entry.board = bv
			store.update(key, func(e *session) {
				e.board = bv
			})
		}
		b := entry.board
		return c.Status(200).Render("board_content", fiber.Map{
			"Board":         &b,
			"CurrentSprint": b.currentSprint(),
		})
	})
	app.Get("/search", handleTabPage(pageSearch))
	app.Get("/issues/new", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isModalRequest(c) {
				return c.Status(401).Render("create_modal", &createFormView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		tab := normalizeTab(c.Query("return_to"))
		entry = ensureScopeViews(c, key, entry, tab == pageSearch)
		form := loadCreateFormFrom(c.Context(), p, entry, c.Query("issue_type"), c.Query("create_from"))
		if form == nil {
			return renderCreateView(c, 400, tab, entry, "請先選擇站台與專案。", nil)
		}
		form.ReturnTo = tab
		return renderCreateView(c, 200, tab, entry, "", form)
	})
	app.Post("/shortcuts", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		curSite, curProj, _, ok := entry.activeBoardScope()
		if !ok {
			return renderSearch(c, 400, entry, "請先選擇 Board 後再建立捷徑。", nil)
		}
		name := strings.TrimSpace(c.FormValue("name"))
		kind := c.FormValue("type")
		if name == "" {
			return renderSearch(c, 400, entry, "請輸入捷徑名稱。", nil)
		}
		item := queryShortcut{Name: name, Type: kind}
		switch kind {
		case searchModeFilter:
			item.FilterID = strings.TrimSpace(c.FormValue("filter_id"))
			if item.FilterID == "" {
				return renderSearch(c, 400, entry, "請選擇要保存的 Filter。", nil)
			}
		case searchModeJQL:
			item.JQL = strings.TrimSpace(c.FormValue("jql"))
			if item.JQL == "" {
				return renderSearch(c, 400, entry, "請輸入要保存的 JQL。", nil)
			}
		default:
			return renderSearch(c, 400, entry, "無效的捷徑類型。", nil)
		}
		if _, err := shortcuts.create(shortcutScope{entry.accountID, curSite.ID, curProj.ID}, item); err != nil {
			return renderSearch(c, 500, entry, "無法保存捷徑。", nil)
		}
		return c.Redirect().To("/search")
	})
	app.Post("/shortcuts/:id/update", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		curSite, curProj, _, ok := entry.activeBoardScope()
		if !ok {
			return renderSearch(c, 400, entry, "請先選擇 Board 後再修改捷徑。", nil)
		}
		name := strings.TrimSpace(c.FormValue("name"))
		jql := strings.TrimSpace(c.FormValue("jql"))
		if name == "" {
			return renderSearch(c, 400, entry, "請輸入捷徑名稱。", nil)
		}
		sc := shortcutScope{entry.accountID, curSite.ID, curProj.ID}
		if _, err := shortcuts.update(sc, c.Params("id"), name, jql); err != nil {
			if errors.Is(err, errEmptyShortcutJQL) {
				return renderSearch(c, 400, entry, "自訂 JQL 不可為空。", nil)
			}
			if errors.Is(err, os.ErrNotExist) {
				return renderSearch(c, 404, entry, "找不到指定的捷徑。", nil)
			}
			return renderSearch(c, 500, entry, "無法更新捷徑。", nil)
		}
		return c.Redirect().To("/search")
	})
	handleSearch := func(c fiber.Ctx, build func(searchView) (searchInput, bool)) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		if _, _, _, ok := entry.activeBoardScope(); !ok {
			return renderSearch(c, 400, entry, "請先選擇 Board 後再執行查詢。", nil)
		}
		sv := ensureSearchView(c.Context(), p, entry)
		in, ok := build(sv)
		if !ok {
			return c.Redirect().To("/search")
		}
		sv, status, err := executeSearch(c.Context(), p, entry, sv, in)
		store.update(key, func(e *session) {
			e.search = sv
		})
		if err != nil {
			entry.search = sv
			return renderSearch(c, status, entry, "", nil)
		}
		return c.Redirect().To("/search")
	}
	app.Post("/shortcuts/:id/run", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		curSite, curProj, _, ok := entry.activeBoardScope()
		if !ok {
			return renderSearch(c, 400, entry, "請先選擇 Board 後再執行捷徑。", nil)
		}
		item, err := shortcuts.get(shortcutScope{entry.accountID, curSite.ID, curProj.ID}, c.Params("id"))
		if err != nil {
			return renderSearch(c, 404, entry, "找不到指定的捷徑。", nil)
		}
		sv := ensureSearchView(c.Context(), p, entry)
		sv, status, err := executeSearch(c.Context(), p, entry, sv, searchInput{
			mode:     item.Type,
			jql:      item.JQL,
			filterID: item.FilterID,
		})
		store.update(key, func(e *session) {
			e.search = sv
		})
		if err != nil {
			entry.search = sv
			return renderSearch(c, status, entry, "", nil)
		}
		return c.Redirect().To("/search")
	})
	app.Post("/search", func(c fiber.Ctx) error {
		return handleSearch(c, func(searchView) (searchInput, bool) {
			return searchInput{
				mode:     c.FormValue("mode"),
				jql:      c.FormValue("jql"),
				filterID: c.FormValue("filter_id"),
			}, true
		})
	})
	app.Post("/search/more", func(c fiber.Ctx) error {
		return handleSearch(c, func(sv searchView) (searchInput, bool) {
			if !sv.Searched || !sv.HasMore || sv.NextPageToken == "" {
				return searchInput{}, false
			}
			return searchInput{
				mode:          sv.Mode,
				jql:           sv.JQL,
				filterID:      sv.FilterID,
				nextPageToken: sv.NextPageToken,
				appendRows:    true,
			}, true
		})
	})
	app.Post("/search/reload", func(c fiber.Ctx) error {
		return handleSearch(c, func(sv searchView) (searchInput, bool) {
			if !sv.Searched {
				return searchInput{}, false
			}
			return searchInput{
				mode:     sv.Mode,
				jql:      sv.JQL,
				filterID: sv.FilterID,
			}, true
		})
	})
	app.Post("/board/sprint", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		curSite, curProj, curBoard, ok := entry.activeBoardScope()
		if !ok {
			return renderHome(c, 400, entry, "請先選擇站台、專案與 Board。", nil)
		}
		sprintID, err := strconv.Atoi(c.FormValue("sprint_id"))
		if err != nil || sprintID <= 0 {
			return renderHome(c, 400, entry, "無效的 Sprint 選擇。", nil)
		}
		bv := entry.board
		if !bv.matches(entry.scope) {
			var loadErr error
			bv, loadErr = loadBoard(c.Context(), p, entry, 0)
			if loadErr != nil {
				return renderHome(c, 502, entry, bv.Error, nil)
			}
		}
		if findSprint(bv.Sprints, sprintID) == nil {
			return renderHome(c, 400, entry, "無效的 Sprint 選擇。", nil)
		}
		if err := fetchSprintCards(c.Context(), p, entry.token, curSite, curProj, curBoard, &bv, sprintID); err != nil {
			return renderHome(c, 502, entry, "無法取得看板卡片資料。", nil)
		}
		store.update(key, func(e *session) {
			e.board = bv
		})
		return c.Redirect().To("/")
	})
	app.Post("/board/reload", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isBoardRequest(c) {
				return c.Status(401).SendString(`<p class="notice notice-err" role="alert">登入已過期，請重新整理並登入。</p>`)
			}
			return c.Redirect().To("/")
		}
		if _, _, _, ok := entry.activeBoardScope(); !ok {
			if isBoardRequest(c) {
				return c.Status(400).SendString(`<p class="notice notice-err" role="alert">請先選擇站台、專案與 Board。</p>`)
			}
			return renderHome(c, 400, entry, "請先選擇站台、專案與 Board。", nil)
		}
		bv, err := loadBoard(c.Context(), p, entry, entry.board.SprintID)
		if err != nil {
			preserved := entry
			preserved.board.Error = bv.Error
			if isBoardRequest(c) {
				b := preserved.board
				return c.Status(502).Render("board_content", fiber.Map{
					"Board":         &b,
					"CurrentSprint": b.currentSprint(),
				})
			}
			return renderHome(c, 502, preserved, "", nil)
		}
		store.update(key, func(e *session) {
			e.board = bv
		})
		if isBoardRequest(c) {
			b := bv
			return c.Status(200).Render("board_content", fiber.Map{
				"Board":         &b,
				"CurrentSprint": b.currentSprint(),
			})
		}
		return c.Redirect().To("/")
	})
	app.Get("/issues/:key", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isDrawerRequest(c) {
				return c.Status(401).Render("issue_drawer", &drawerView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		curSite := entry.currentSite()
		curProj := entry.currentProject()
		if curSite == nil || curProj == nil {
			if isDrawerRequest(c) {
				return c.Status(400).Render("issue_drawer", &drawerView{Error: "請先選擇站台與專案。"})
			}
			return renderHome(c, 400, entry, "請先選擇站台與專案。", nil)
		}
		standalone := isStandaloneRequest(c)
		issueKey := strings.TrimSpace(c.Params("key"))
		detail, err := p.issueDetail(c.Context(), entry.token, issueDetailQuery{
			siteID:    curSite.ID,
			siteURL:   curSite.URL,
			projectID: curProj.ID,
			boardID:   entry.scope.boardID,
			issueKey:  issueKey,
		})
		status := 200
		var dv *drawerView
		if err != nil {
			if errors.Is(err, errCrossProjectIssue) {
				status = 403
				dv = &drawerView{Standalone: standalone, Error: "此票不屬於目前選定的專案。"}
			} else {
				status = 502
				var je jiraError
				if errors.As(err, &je) && (je.StatusCode == 403 || je.StatusCode == 404) {
					status = je.StatusCode
				}
				dv = &drawerView{Standalone: standalone, Error: "無法讀取票券內容。"}
			}
			if !standalone {
				store.update(key, func(e *session) {
					e.drawer = nil
				})
			}
		} else {
			dv = &drawerView{Standalone: standalone, Issue: &detail}
			populateDrawerActions(c.Context(), p, entry, curSite, curProj, dv)
			if !standalone {
				store.update(key, func(e *session) {
					e.drawer = dv
				})
			}
		}
		if isDrawerRequest(c) {
			return c.Status(status).Render("issue_drawer", dv)
		}
		if standalone {
			title := issueKey
			if dv.Issue != nil && dv.Issue.Key != "" {
				title = dv.Issue.Key
			}
			return c.Status(status).Render("issue_page", fiber.Map{
				"Title":  title,
				"Drawer": dv,
			})
		}
		entry.drawer = dv
		return renderSearch(c, status, entry, "", nil)
	})
	withDrawerWrite := func(c fiber.Ctx, actionLabel string, fn func(key string, entry session, curSite *site, curProj *project, dv *drawerView, render func(int, *drawerView, string) error, commit func(*drawerView) error) error) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isDrawerRequest(c) {
				return c.Status(401).Render("issue_drawer", &drawerView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		curSite := entry.currentSite()
		curProj := entry.currentProject()
		if curSite == nil || curProj == nil {
			if isDrawerRequest(c) {
				return c.Status(400).Render("issue_drawer", &drawerView{Error: "請先選擇站台與專案。"})
			}
			return renderHome(c, 400, entry, "請先選擇站台與專案。", nil)
		}
		standalone := isStandaloneRequest(c)
		renderDrawerOrHome := func(status int, dv *drawerView, homeMsg string) error {
			if dv != nil {
				dv.Standalone = standalone
			}
			if isDrawerRequest(c) {
				return c.Status(status).Render("issue_drawer", dv)
			}
			if standalone {
				title := strings.TrimSpace(c.Params("key"))
				if dv != nil && dv.Issue != nil && dv.Issue.Key != "" {
					title = dv.Issue.Key
				}
				return c.Status(status).Render("issue_page", fiber.Map{
					"Title":  title,
					"Drawer": dv,
				})
			}
			if dv != nil && dv.Issue != nil {
				entry.drawer = dv
			}
			return renderSearch(c, status, entry, homeMsg, nil)
		}
		if c.FormValue("site_id") != curSite.ID || c.FormValue("project_id") != curProj.ID {
			msg := "提交目標與目前選定的站台或專案不符，未送出" + actionLabel + "。"
			return renderDrawerOrHome(400, &drawerView{Error: msg}, msg)
		}
		if !slices.Contains(curSite.Scopes, jiraWriteScope) {
			msg := "目前站台未授權寫入權限（write:jira-work），無法" + actionLabel + "。"
			return renderDrawerOrHome(403, &drawerView{Error: msg}, msg)
		}
		issueKey := strings.TrimSpace(c.Params("key"))
		var dv *drawerView
		if entry.drawer != nil && entry.drawer.Issue != nil && entry.drawer.Issue.Key == issueKey && entry.drawer.SiteID == curSite.ID && entry.drawer.ProjectID == curProj.ID {
			copyDV := *entry.drawer
			copyIssue := *entry.drawer.Issue
			copyDV.Issue = &copyIssue
			dv = &copyDV
		} else {
			detail, err := p.issueDetail(c.Context(), entry.token, issueDetailQuery{
				siteID:    curSite.ID,
				siteURL:   curSite.URL,
				projectID: curProj.ID,
				boardID:   entry.scope.boardID,
				issueKey:  issueKey,
			})
			if err != nil {
				status := 502
				msg := "無法讀取票券內容。"
				if errors.Is(err, errCrossProjectIssue) {
					status = 403
					msg = "此票不屬於目前選定的專案。"
				}
				return renderDrawerOrHome(status, &drawerView{Error: msg}, msg)
			}
			dv = &drawerView{Issue: &detail}
			populateDrawerActions(c.Context(), p, entry, curSite, curProj, dv)
		}
		dv.Standalone = standalone
		dv.SavedMessage = ""
		dv.Error = ""
		commitDrawer := func(updated *drawerView) error {
			updated.Standalone = standalone
			updatedRows := updateSearchRowInPlace(entry.search.Rows, updated.Issue)
			updatedBoard := updateBoardCardInPlace(entry.board, updated.Issue)
			store.update(key, func(e *session) {
				if !standalone || (e.drawer != nil && e.drawer.Issue != nil && e.drawer.Issue.Key == updated.Issue.Key) {
					stored := *updated
					stored.Standalone = false
					e.drawer = &stored
				}
				e.search.Rows = updatedRows
				e.board = updatedBoard
			})
			if !standalone {
				entry.drawer = updated
			}
			entry.search.Rows = updatedRows
			entry.board = updatedBoard
			return renderDrawerOrHome(200, updated, "")
		}
		return fn(key, entry, curSite, curProj, dv, renderDrawerOrHome, commitDrawer)
	}
	app.Post("/issues/:key/edit", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "變更", func(key string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			issueKey := dv.Issue.Key
			submitted := issueInput{
				Summary:     c.FormValue("summary"),
				Description: strings.ReplaceAll(c.FormValue("description"), "\r\n", "\n"),
				Assignee:    c.FormValue("assignee"),
				Epic:        c.FormValue("epic"),
				Priority:    c.FormValue("priority"),
				StoryPoints: c.FormValue("story_points"),
			}
			dv.Input = submitted

			renderEditErr := func(status int, msg string) error {
				dv.Error = msg
				dv.Dirty = true
				store.update(key, func(e *session) {
					e.drawer = dv
				})
				return renderDrawerOrHome(status, dv, "")
			}

			changed := make(map[string]any)
			nextIssue := *dv.Issue
			if dv.EditSummary {
				s := strings.TrimSpace(submitted.Summary)
				if s == "" {
					return renderEditErr(400, "標題不可為空。")
				}
				if s != dv.Issue.Summary {
					changed["summary"] = s
					nextIssue.Summary = s
				}
			}
			if dv.EditDescription && !dv.Issue.HasRichFormat {
				if submitted.Description != dv.Issue.Description {
					if strings.TrimSpace(submitted.Description) == "" {
						changed["description"] = nil
						nextIssue.Description = ""
					} else {
						changed["description"] = plainTextToADF(submitted.Description)
						nextIssue.Description = submitted.Description
					}
				}
			}
			if dv.EditAssignee {
				asg := strings.TrimSpace(submitted.Assignee)
				if asg != dv.Issue.AssigneeID {
					if asg == "" {
						changed["assignee"] = nil
						nextIssue.AssigneeID = ""
						nextIssue.Assignee = "未指派"
					} else {
						changed["assignee"] = map[string]string{"accountId": asg}
						nextIssue.AssigneeID = asg
						nextIssue.Assignee = asg
						for _, u := range dv.Assignees {
							if u.AccountID == asg {
								nextIssue.Assignee = u.DisplayName
								break
							}
						}
					}
				}
			}
			if dv.EditEpic {
				epicKey := strings.TrimSpace(submitted.Epic)
				if epicKey != dv.Issue.EpicKey {
					if epicKey == "" {
						changed[dv.EpicFieldID] = nil
						nextIssue.EpicKey = ""
						nextIssue.Epic = ""
					} else {
						if dv.EpicFieldID == "parent" {
							changed["parent"] = map[string]string{"key": epicKey}
						} else {
							changed[dv.EpicFieldID] = epicKey
						}
						nextIssue.EpicKey = epicKey
						nextIssue.Epic = epicKey
						for _, ep := range dv.Epics {
							if ep.Key == epicKey {
								nextIssue.Epic = formatEpicLabel(ep.Key, ep.Summary)
								break
							}
						}
					}
				}
			}
			if dv.EditPriority {
				pri := strings.TrimSpace(submitted.Priority)
				if pri != "" && pri != dv.Issue.PriorityID {
					priName := pri
					if len(dv.Priorities) > 0 {
						valid := false
						for _, opt := range dv.Priorities {
							if opt.ID == pri {
								valid = true
								priName = opt.Name
								break
							}
						}
						if !valid {
							return renderEditErr(400, "無效的優先級選擇。")
						}
					}
					changed["priority"] = map[string]string{"id": pri}
					nextIssue.PriorityID = pri
					nextIssue.Priority = priName
				}
			}
			if dv.EditStoryPoints {
				rawPts := strings.TrimSpace(submitted.StoryPoints)
				if rawPts != dv.Issue.Points {
					if rawPts == "" {
						changed[dv.StoryPointsFieldID] = nil
						nextIssue.Points = ""
					} else {
						pts, err := strconv.ParseFloat(rawPts, 64)
						if err != nil {
							return renderEditErr(400, "點數必須為數字。")
						}
						changed[dv.StoryPointsFieldID] = pts
						nextIssue.Points = strconv.FormatFloat(pts, 'f', -1, 64)
					}
				}
			}

			if len(changed) > 0 {
				if err := p.updateIssue(c.Context(), entry.token, curSite.ID, issueKey, changed); err != nil {
					status, msg := jiraWriteError(err, "儲存失敗：", "無法連線至 Jira 儲存變更。")
					return renderEditErr(status, msg)
				}
			}

			dv.Issue = &nextIssue
			dv.Input = issueInputFromDetail(dv.Issue)
			dv.Dirty = false
			dv.SavedMessage = "已儲存變更。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/transition", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "轉換", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			issueKey := dv.Issue.Key
			transitions, err := p.issueTransitions(c.Context(), entry.token, curSite.ID, issueKey)
			if err != nil {
				dv.Error = "無法取得可用的狀態轉換。"
				return renderDrawerOrHome(502, dv, "")
			}
			dv.Transitions = transitions
			trID := strings.TrimSpace(c.FormValue("transition_id"))
			var chosen *issueTransition
			for i := range transitions {
				if transitions[i].ID == trID {
					chosen = &transitions[i]
					break
				}
			}
			if chosen == nil {
				dv.Error = "無效或已不可用的狀態轉換。"
				return renderDrawerOrHome(400, dv, "")
			}
			if chosen.NeedsScreen {
				dv.Error = "此轉換需要補填特殊欄位，請前往 Jira 原頁執行。"
				return renderDrawerOrHome(400, dv, "")
			}
			if err := p.transitionIssue(c.Context(), entry.token, curSite.ID, issueKey, chosen.ID); err != nil {
				status, msg := jiraWriteError(err, "狀態轉換失敗：", "無法連線至 Jira 執行狀態轉換。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			nextStatus := chosen.ToStatus
			if nextStatus == "" {
				nextStatus = chosen.Name
			}
			dv.Issue.Status = nextStatus
			if nextTransitions, err := p.issueTransitions(c.Context(), entry.token, curSite.ID, issueKey); err == nil {
				dv.Transitions = nextTransitions
			} else {
				dv.Transitions = nil
			}
			dv.SavedMessage = "已轉換狀態為 " + nextStatus + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/sprint", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "排程", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			populateDrawerTargetSprint(entry, curSite, dv)
			if dv.TargetSprint == nil {
				dv.Error = dv.ScheduleDisabledReason
				return renderDrawerOrHome(400, dv, "")
			}
			sprintID, err := strconv.Atoi(strings.TrimSpace(c.FormValue("sprint_id")))
			if err != nil || sprintID != dv.TargetSprint.ID {
				dv.Error = "目標 Sprint 與目前看板選定不符，未送出排程。"
				return renderDrawerOrHome(400, dv, "")
			}
			if err := p.addIssueToSprint(c.Context(), entry.token, curSite.ID, dv.TargetSprint.ID, dv.Issue.Key); err != nil {
				status, msg := jiraWriteError(err, "加入 Sprint 失敗：", "無法連線至 Jira 執行排程。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			dv.Issue.Sprint = dv.TargetSprint.Name
			found := false
			for _, sp := range dv.Issue.Sprints {
				if sp.ID == dv.TargetSprint.ID || sp.Name == dv.TargetSprint.Name {
					found = true
					break
				}
			}
			if !found {
				dv.Issue.Sprints = append(append([]issueSprint(nil), dv.Issue.Sprints...), issueSprint{
					ID:    dv.TargetSprint.ID,
					Name:  dv.TargetSprint.Name,
					State: dv.TargetSprint.State,
				})
				sortIssueSprintsDesc(dv.Issue.Sprints)
			}
			dv.HasRemovableSprint = hasRemovableSprint(dv.Issue.Sprints)
			dv.SavedMessage = "已加入 Sprint：" + dv.TargetSprint.Name + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/sprint/clear", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "移出 Sprint", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			if err := p.clearIssueSprints(c.Context(), entry.token, curSite.ID, dv.Issue.Key, dv.Issue.SprintFieldID); err != nil {
				status, msg := jiraWriteError(err, "移出 Sprint 失敗：", "無法連線至 Jira 移出 Sprint。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			var remaining []issueSprint
			for _, sp := range dv.Issue.Sprints {
				if strings.EqualFold(sp.State, "closed") {
					remaining = append(remaining, sp)
				}
			}
			dv.Issue.Sprints = remaining
			dv.HasRemovableSprint = false
			if len(remaining) == 0 {
				dv.Issue.Sprint = "未排入"
				dv.SavedMessage = "已移出 Sprint 並回到 Backlog。"
			} else {
				dv.Issue.Sprint = remaining[0].Name
				dv.SavedMessage = "已移出進行中／未來 Sprint（已結束的歷史 Sprint 由 Jira 保留無法移除）。"
			}
			return commitDrawer(dv)
		})
	})
	parseLinkOption := func(raw string, allowed []linkDirectionOption) (string, string, bool) {
		dir, name, ok := strings.Cut(strings.TrimSpace(raw), "|")
		if !ok || (dir != "outward" && dir != "inward") || strings.TrimSpace(name) == "" {
			return "", "", false
		}
		if len(allowed) > 0 {
			found := false
			for _, opt := range allowed {
				if opt.Value == raw {
					found = true
					break
				}
			}
			if !found {
				return "", "", false
			}
		}
		return dir, strings.TrimSpace(name), true
	}
	refreshDrawerLinks := func(ctx context.Context, entry session, curSite *site, curProj *project, dv *drawerView) {
		if refreshed, err := p.issueDetail(ctx, entry.token, issueDetailQuery{
			siteID:    curSite.ID,
			siteURL:   curSite.URL,
			projectID: curProj.ID,
			boardID:   entry.scope.boardID,
			issueKey:  dv.Issue.Key,
		}); err == nil {
			dv.Issue.Links = refreshed.Links
		}
	}
	app.Post("/issues/:key/links", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "關聯票券", func(_ string, entry session, curSite *site, curProj *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			if len(dv.LinkOptions) == 0 {
				if opts, err := p.issueLinkTypes(c.Context(), entry.token, curSite.ID); err == nil {
					dv.LinkOptions = opts
					dv.CanManageLinks = len(opts) > 0
				}
			}
			dir, typeName, ok := parseLinkOption(c.FormValue("relation"), dv.LinkOptions)
			if !ok {
				dv.Error = "請選擇有效的關聯類型。"
				return renderDrawerOrHome(400, dv, "")
			}
			targetKey := strings.ToUpper(strings.TrimSpace(c.FormValue("target_key")))
			if targetKey == "" {
				dv.Error = "請輸入要關聯的票號（例如 PROJ-123）。"
				return renderDrawerOrHome(400, dv, "")
			}
			if strings.EqualFold(targetKey, dv.Issue.Key) {
				dv.Error = "無法將票券關聯至自己。"
				return renderDrawerOrHome(400, dv, "")
			}
			if err := p.createIssueLink(c.Context(), entry.token, curSite.ID, dv.Issue.Key, targetKey, dir, typeName); err != nil {
				status, msg := jiraWriteError(err, "新增關聯失敗：", "無法連線至 Jira 新增關聯票券。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			refreshDrawerLinks(c.Context(), entry, curSite, curProj, dv)
			dv.SavedMessage = "已新增關聯票券：" + targetKey + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/links/:linkId/edit", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "修改關聯票券", func(_ string, entry session, curSite *site, curProj *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			linkID := strings.TrimSpace(c.Params("linkId"))
			var existing *issueLink
			for i := range dv.Issue.Links {
				if dv.Issue.Links[i].ID == linkID {
					existing = &dv.Issue.Links[i]
					break
				}
			}
			if existing == nil {
				dv.Error = "找不到指定的關聯票券。"
				return renderDrawerOrHome(404, dv, "")
			}
			if len(dv.LinkOptions) == 0 {
				if opts, err := p.issueLinkTypes(c.Context(), entry.token, curSite.ID); err == nil {
					dv.LinkOptions = opts
					dv.CanManageLinks = len(opts) > 0
				}
			}
			relation := strings.TrimSpace(c.FormValue("relation"))
			dir, typeName, ok := parseLinkOption(relation, dv.LinkOptions)
			if !ok {
				dv.Error = "請選擇有效的關聯類型。"
				return renderDrawerOrHome(400, dv, "")
			}
			targetKey := strings.ToUpper(strings.TrimSpace(c.FormValue("target_key")))
			if targetKey == "" {
				dv.Error = "請輸入要關聯的票號（例如 PROJ-123）。"
				return renderDrawerOrHome(400, dv, "")
			}
			if strings.EqualFold(targetKey, dv.Issue.Key) {
				dv.Error = "無法將票券關聯至自己。"
				return renderDrawerOrHome(400, dv, "")
			}
			if existing.OptionValue == relation && strings.EqualFold(existing.TargetKey, targetKey) {
				dv.SavedMessage = "已更新關聯票券。"
				return commitDrawer(dv)
			}
			if err := p.createIssueLink(c.Context(), entry.token, curSite.ID, dv.Issue.Key, targetKey, dir, typeName); err != nil {
				status, msg := jiraWriteError(err, "更新關聯失敗：", "無法連線至 Jira 更新關聯票券。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			if err := p.deleteIssueLink(c.Context(), entry.token, curSite.ID, linkID); err != nil {
				refreshDrawerLinks(c.Context(), entry, curSite, curProj, dv)
				status, msg := jiraWriteError(err, "已建立新關聯，但移除舊關聯失敗：", "已建立新關聯，但無法連線至 Jira 移除舊關聯。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			refreshDrawerLinks(c.Context(), entry, curSite, curProj, dv)
			dv.SavedMessage = "已更新關聯票券：" + targetKey + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/links/:linkId/delete", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "刪除關聯票券", func(_ string, entry session, curSite *site, curProj *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			linkID := strings.TrimSpace(c.Params("linkId"))
			if linkID == "" {
				dv.Error = "無效的關聯票券 ID。"
				return renderDrawerOrHome(400, dv, "")
			}
			if err := p.deleteIssueLink(c.Context(), entry.token, curSite.ID, linkID); err != nil {
				status, msg := jiraWriteError(err, "刪除關聯失敗：", "無法連線至 Jira 刪除關聯票券。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			dv.Issue.Links = slices.DeleteFunc(append([]issueLink(nil), dv.Issue.Links...), func(l issueLink) bool {
				return l.ID == linkID
			})
			refreshDrawerLinks(c.Context(), entry, curSite, curProj, dv)
			dv.SavedMessage = "已移除關聯票券。"
			return commitDrawer(dv)
		})
	})
	app.Get("/api/labels", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		curSite := entry.currentSite()
		if entry.token == "" || curSite == nil {
			return c.Status(401).JSON(fiber.Map{"labels": []string{}})
		}
		labels, err := p.suggestLabels(c.Context(), entry.token, curSite.ID, c.Query("q"))
		if err != nil {
			return c.Status(200).JSON(fiber.Map{"labels": []string{}})
		}
		if labels == nil {
			labels = []string{}
		}
		return c.Status(200).JSON(fiber.Map{"labels": labels})
	})
	app.Post("/issues/:key/labels", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "新增 Label", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			label := strings.TrimSpace(c.FormValue("label"))
			if label == "" {
				dv.Error = "請輸入要新增的 Label。"
				return renderDrawerOrHome(400, dv, "")
			}
			if strings.ContainsAny(label, " \t\r\n") {
				dv.Error = "Label 不可包含空白字元。"
				return renderDrawerOrHome(400, dv, "")
			}
			next := append([]string(nil), dv.Issue.Labels...)
			if !slices.Contains(next, label) {
				next = append(next, label)
				if err := p.updateIssue(c.Context(), entry.token, curSite.ID, dv.Issue.Key, map[string]any{"labels": next}); err != nil {
					status, msg := jiraWriteError(err, "新增 Label 失敗：", "無法連線至 Jira 新增 Label。")
					dv.Error = msg
					return renderDrawerOrHome(status, dv, "")
				}
			}
			dv.Issue.Labels = next
			dv.SavedMessage = "已新增 Label：" + label + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/labels/edit", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "修改 Label", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			oldLabel := strings.TrimSpace(c.FormValue("old_label"))
			newLabel := strings.TrimSpace(c.FormValue("new_label"))
			if oldLabel == "" || !slices.Contains(dv.Issue.Labels, oldLabel) {
				dv.Error = "找不到指定的 Label。"
				return renderDrawerOrHome(404, dv, "")
			}
			if newLabel == "" {
				dv.Error = "請輸入新的 Label 名稱。"
				return renderDrawerOrHome(400, dv, "")
			}
			if strings.ContainsAny(newLabel, " \t\r\n") {
				dv.Error = "Label 不可包含空白字元。"
				return renderDrawerOrHome(400, dv, "")
			}
			if oldLabel == newLabel {
				dv.SavedMessage = "已更新 Label。"
				return commitDrawer(dv)
			}
			var next []string
			for _, cur := range dv.Issue.Labels {
				val := cur
				if cur == oldLabel {
					val = newLabel
				}
				if !slices.Contains(next, val) {
					next = append(next, val)
				}
			}
			if err := p.updateIssue(c.Context(), entry.token, curSite.ID, dv.Issue.Key, map[string]any{"labels": next}); err != nil {
				status, msg := jiraWriteError(err, "更新 Label 失敗：", "無法連線至 Jira 更新 Label。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			dv.Issue.Labels = next
			dv.SavedMessage = "已更新 Label：" + newLabel + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/issues/:key/labels/delete", func(c fiber.Ctx) error {
		return withDrawerWrite(c, "刪除 Label", func(_ string, entry session, curSite *site, _ *project, dv *drawerView, renderDrawerOrHome func(int, *drawerView, string) error, commitDrawer func(*drawerView) error) error {
			label := strings.TrimSpace(c.FormValue("label"))
			if label == "" {
				dv.Error = "請指定要刪除的 Label。"
				return renderDrawerOrHome(400, dv, "")
			}
			next := slices.DeleteFunc(append([]string(nil), dv.Issue.Labels...), func(cur string) bool {
				return cur == label
			})
			if err := p.updateIssue(c.Context(), entry.token, curSite.ID, dv.Issue.Key, map[string]any{"labels": next}); err != nil {
				status, msg := jiraWriteError(err, "刪除 Label 失敗：", "無法連線至 Jira 刪除 Label。")
				dv.Error = msg
				return renderDrawerOrHome(status, dv, "")
			}
			dv.Issue.Labels = next
			dv.SavedMessage = "已刪除 Label：" + label + "。"
			return commitDrawer(dv)
		})
	})
	app.Post("/drawer/close", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isDrawerRequest(c) {
				return c.Status(401).Render("issue_drawer", &drawerView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		store.update(key, func(e *session) {
			e.drawer = nil
		})
		if isDrawerRequest(c) {
			return c.SendStatus(204)
		}
		return c.Redirect().To(tabPath(normalizeTab(c.FormValue("return_to"))))
	})
	app.Post("/issues", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isModalRequest(c) {
				return c.Status(401).Render("create_modal", &createFormView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		returnTab := normalizeTab(c.FormValue("return_to"))
		curSite := entry.currentSite()
		curProj := entry.currentProject()
		if curSite == nil || curProj == nil {
			return renderCreateView(c, 400, returnTab, entry, "請先選擇站台與專案。", nil)
		}
		siteID := c.FormValue("site_id")
		projectID := c.FormValue("project_id")
		issueTypeID := c.FormValue("issue_type")
		createFrom := c.FormValue("create_from")
		addToSprint := c.FormValue("add_to_sprint") == "1"
		form := loadCreateFormFrom(c.Context(), p, entry, issueTypeID, createFrom)
		if form == nil {
			return renderCreateView(c, 400, returnTab, entry, "請先選擇站台與專案。", nil)
		}
		form.ReturnTo = returnTab
		form.AddToSprint = addToSprint
		form.Input = issueInput{
			Summary:     c.FormValue("summary"),
			Description: c.FormValue("description"),
			Assignee:    c.FormValue("assignee"),
			Priority:    c.FormValue("priority"),
			StoryPoints: c.FormValue("story_points"),
		}
		if siteID != curSite.ID || projectID != curProj.ID {
			form.Error = "提交目標與目前選定的站台或專案不符，未送出變更。"
			return renderCreateView(c, 400, returnTab, entry, "", form)
		}
		if form.ReadOnly {
			return renderCreateView(c, 403, returnTab, entry, "", form)
		}
		if form.Error != "" {
			return renderCreateView(c, 502, returnTab, entry, "", form)
		}
		if issueTypeID == "" || form.SelectedIssueType != issueTypeID {
			form.Error = "無效的票種選擇。"
			return renderCreateView(c, 400, returnTab, entry, "", form)
		}
		if len(form.SpecialRequiredFields) > 0 {
			form.Error = "此票種包含特殊必填欄位，請使用 Jira 原生畫面開票。"
			return renderCreateView(c, 400, returnTab, entry, "", form)
		}
		if addToSprint {
			if form.TargetSprint == nil {
				form.Error = "目前沒有可用的目標 Sprint，請取消勾選或先選擇 Sprint。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
			sprintID, err := strconv.Atoi(strings.TrimSpace(c.FormValue("sprint_id")))
			if err != nil || sprintID != form.TargetSprint.ID {
				form.Error = "目標 Sprint 與目前看板選定不符，未送出建立。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
		}
		draft := issueDraft{ProjectID: curProj.ID, IssueTypeID: issueTypeID}
		if form.HasSummary {
			draft.Summary = strings.TrimSpace(form.Input.Summary)
			if form.SummaryRequired && draft.Summary == "" {
				form.Error = "請輸入標題。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
		}
		if form.HasDescription {
			if strings.TrimSpace(form.Input.Description) != "" {
				draft.Description = form.Input.Description
			} else if form.DescriptionRequired {
				form.Error = "請輸入描述。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
		}
		if form.HasAssignee {
			draft.AssigneeAccountID = strings.TrimSpace(form.Input.Assignee)
			if form.AssigneeRequired && draft.AssigneeAccountID == "" {
				form.Error = "請選擇負責人。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
		}
		var postCreatePriorityID string
		if form.HasPriority {
			selectedPri := strings.TrimSpace(form.Input.Priority)
			if form.PriorityRequired && selectedPri == "" {
				form.Error = "請選擇優先級。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
			if selectedPri != "" && len(form.Priorities) > 0 {
				valid := false
				for _, opt := range form.Priorities {
					if opt.ID == selectedPri {
						valid = true
						break
					}
				}
				if !valid {
					form.Error = "無效的優先級選擇。"
					return renderCreateView(c, 400, returnTab, entry, "", form)
				}
			}
			if form.PriorityOnCreateScreen {
				draft.PriorityID = selectedPri
			} else {
				postCreatePriorityID = selectedPri
			}
		}
		if form.HasStoryPoints {
			rawPts := strings.TrimSpace(form.Input.StoryPoints)
			if form.StoryPointsRequired && rawPts == "" {
				form.Error = "請輸入點數。"
				return renderCreateView(c, 400, returnTab, entry, "", form)
			}
			if rawPts != "" {
				pts, err := strconv.ParseFloat(rawPts, 64)
				if err != nil {
					form.Error = "點數必須為數字。"
					return renderCreateView(c, 400, returnTab, entry, "", form)
				}
				draft.StoryPointsFieldID = form.StoryPointsFieldID
				draft.StoryPoints = &pts
			}
		}
		created, err := p.createIssue(c.Context(), entry.token, curSite.ID, draft)
		if err != nil {
			status := 502
			var je jiraError
			if errors.As(err, &je) {
				if je.StatusCode == 400 || je.StatusCode == 403 {
					status = je.StatusCode
				}
				form.Error = "建立失敗：" + je.Message
			} else {
				form.Error = "無法連線至 Jira 建立 issue。"
			}
			return renderCreateView(c, status, returnTab, entry, "", form)
		}
		if postCreatePriorityID != "" {
			if err := p.updateIssue(c.Context(), entry.token, curSite.ID, created.Key, map[string]any{
				"priority": map[string]string{"id": postCreatePriorityID},
			}); err != nil {
				_, msg := jiraWriteError(err, "但設定優先級失敗：", "但無法連線至 Jira 設定優先級。")
				form.PriorityWarning = msg
			}
		}
		form.CreatedKey = created.Key
		form.CreatedURL = jiraURL(curSite.URL, "/browse/"+url.PathEscape(created.Key))
		form.Input = issueInput{}
		if addToSprint && form.TargetSprint != nil {
			if err := p.addIssueToSprint(c.Context(), entry.token, curSite.ID, form.TargetSprint.ID, created.Key); err != nil {
				status, msg := jiraWriteError(err, "已建立票，但加入 Sprint 失敗：", "已建立票，但無法連線至 Jira 加入 Sprint。")
				retry := &pendingSprintRetry{
					SiteID:     curSite.ID,
					ProjectID:  curProj.ID,
					IssueKey:   created.Key,
					IssueURL:   form.CreatedURL,
					SprintID:   form.TargetSprint.ID,
					SprintName: form.TargetSprint.Name,
					Error:      msg,
				}
				store.update(key, func(e *session) {
					e.pendingSprintRetry = retry
				})
				entry.pendingSprintRetry = retry
				form.PendingRetry = retry
				return renderCreateView(c, status, returnTab, entry, "", form)
			}
			form.CreatedSprintName = form.TargetSprint.Name
		}
		store.update(key, func(e *session) {
			e.pendingSprintRetry = nil
		})
		entry.pendingSprintRetry = nil
		form.PendingRetry = nil
		return renderCreateView(c, 200, returnTab, entry, "", form)
	})
	app.Post("/issues/retry-sprint", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			if isModalRequest(c) {
				return c.Status(401).Render("create_modal", &createFormView{Error: "登入已過期，請重新整理並登入。"})
			}
			return c.Redirect().To("/")
		}
		returnTab := normalizeTab(c.FormValue("return_to"))
		curSite := entry.currentSite()
		curProj := entry.currentProject()
		if curSite == nil || curProj == nil {
			return renderCreateView(c, 400, returnTab, entry, "請先選擇站台與專案。", nil)
		}
		form := loadCreateForm(c.Context(), p, entry, "")
		if form != nil {
			form.ReturnTo = returnTab
		}
		retry := entry.pendingSprintRetry
		if retry == nil {
			if form != nil {
				form.Error = "目前沒有待重試的 Sprint 排程。"
			}
			return renderCreateView(c, 400, returnTab, entry, "", form)
		}
		sprintID, err := strconv.Atoi(strings.TrimSpace(c.FormValue("sprint_id")))
		if err != nil || !retry.matches(c.FormValue("site_id"), c.FormValue("project_id"), c.FormValue("issue_key"), sprintID) || retry.SiteID != curSite.ID || retry.ProjectID != curProj.ID {
			if form != nil {
				form.Error = "重試目標與原建立的票或 Sprint 不符，未送出排程。"
			}
			return renderCreateView(c, 400, returnTab, entry, "", form)
		}
		if !slices.Contains(curSite.Scopes, jiraWriteScope) {
			if form != nil {
				form.Error = "目前站台未授權寫入權限（write:jira-work），無法加入 Sprint。"
			}
			return renderCreateView(c, 403, returnTab, entry, "", form)
		}
		if err := p.addIssueToSprint(c.Context(), entry.token, retry.SiteID, retry.SprintID, retry.IssueKey); err != nil {
			status, msg := jiraWriteError(err, "重試加入 Sprint 失敗：", "無法連線至 Jira 加入 Sprint。")
			updated := *retry
			updated.Error = msg
			store.update(key, func(e *session) {
				e.pendingSprintRetry = &updated
			})
			entry.pendingSprintRetry = &updated
			if form != nil {
				form.PendingRetry = &updated
			}
			return renderCreateView(c, status, returnTab, entry, "", form)
		}
		store.update(key, func(e *session) {
			e.pendingSprintRetry = nil
		})
		entry.pendingSprintRetry = nil
		if form != nil {
			form.PendingRetry = nil
			form.CreatedKey = retry.IssueKey
			form.CreatedURL = retry.IssueURL
			form.CreatedSprintName = retry.SprintName
		}
		return renderCreateView(c, 200, returnTab, entry, "", form)
	})
	guardUnsavedSwitch := func(c fiber.Ctx, key string, entry session, returnTab string, target pendingSwitch) (bool, error) {
		if entry.drawer == nil || entry.drawer.Issue == nil {
			return false, nil
		}
		if (!entry.drawer.Dirty && c.FormValue("dirty") != "1") || c.FormValue("discard_draft") == "1" {
			return false, nil
		}
		copyDV := *entry.drawer
		copyDV.Dirty = true
		args := c.Request().PostArgs()
		if args.Has("draft_summary") {
			copyDV.Input.Summary = c.FormValue("draft_summary")
		}
		if args.Has("draft_description") {
			copyDV.Input.Description = strings.ReplaceAll(c.FormValue("draft_description"), "\r\n", "\n")
		}
		if args.Has("draft_assignee") {
			copyDV.Input.Assignee = c.FormValue("draft_assignee")
		}
		if args.Has("draft_epic") {
			copyDV.Input.Epic = c.FormValue("draft_epic")
		}
		if args.Has("draft_priority") {
			copyDV.Input.Priority = c.FormValue("draft_priority")
		}
		if args.Has("draft_story_points") {
			copyDV.Input.StoryPoints = c.FormValue("draft_story_points")
		}
		ps := &target
		store.update(key, func(e *session) {
			e.drawer = &copyDV
			e.pendingSwitch = ps
		})
		entry.drawer = &copyDV
		entry.pendingSwitch = ps
		return true, renderPage(c, 409, returnTab, entry, "", nil, false)
	}
	app.Post("/scope/cancel-switch", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		store.update(key, func(e *session) {
			e.pendingSwitch = nil
		})
		return c.Redirect().To(tabPath(normalizeTab(c.FormValue("return_to"))))
	})
	app.Post("/scope/site", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		returnTab := normalizeTab(c.FormValue("return_to"))
		siteID := c.FormValue("site_id")
		targetSite := findSite(entry.sites, siteID)
		if targetSite == nil {
			return renderPage(c, 400, returnTab, entry, "無效的站台選擇。", nil, false)
		}
		if blocked, err := guardUnsavedSwitch(c, key, entry, returnTab, pendingSwitch{"/scope/site", "site_id", siteID, targetSite.Name}); blocked {
			return err
		}
		sc, boardErr, err := restoreSiteScope(c.Context(), p, prefs, entry.accountID, entry.token, siteID)
		if err != nil {
			return renderPage(c, 502, returnTab, entry, "無法取得該站台的專案清單。", nil, false)
		}
		if err := prefs.saveSite(entry.accountID, siteID); err != nil {
			return renderPage(c, 500, returnTab, entry, "無法保存站台偏好。", nil, false)
		}
		store.update(key, func(e *session) {
			e.scope = sc
			e.clearViews()
		})
		if boardErr != nil {
			return renderPage(c, 502, returnTab, store.current(key), "無法取得該專案的 Scrum Board 清單。", nil, false)
		}
		return c.Redirect().To(tabPath(returnTab))
	})
	app.Post("/scope/project", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		returnTab := normalizeTab(c.FormValue("return_to"))
		if entry.currentSite() == nil {
			return renderPage(c, 400, returnTab, entry, "請先選擇站台。", nil, false)
		}
		projectID := c.FormValue("project_id")
		targetProj := findProject(entry.scope.projects, projectID)
		if targetProj == nil {
			return renderPage(c, 400, returnTab, entry, "無效的專案選擇。", nil, false)
		}
		if blocked, err := guardUnsavedSwitch(c, key, entry, returnTab, pendingSwitch{"/scope/project", "project_id", projectID, targetProj.Name}); blocked {
			return err
		}
		boards, boardID, err := restoreProjectScope(c.Context(), p, prefs, entry.accountID, entry.token, entry.scope.siteID, projectID)
		if err != nil {
			return renderPage(c, 502, returnTab, entry, "無法取得該專案的 Scrum Board 清單。", nil, false)
		}
		if err := prefs.saveProject(entry.accountID, entry.scope.siteID, projectID); err != nil {
			return renderPage(c, 500, returnTab, entry, "無法保存專案偏好。", nil, false)
		}
		store.update(key, func(e *session) {
			e.scope.projectID = projectID
			e.scope.boards = boards
			e.scope.boardID = boardID
			e.clearViews()
		})
		return c.Redirect().To(tabPath(returnTab))
	})
	app.Post("/scope/board", func(c fiber.Ctx) error {
		key := c.Cookies(sessionCookie)
		entry := store.current(key)
		if entry.token == "" {
			return c.Redirect().To("/")
		}
		returnTab := normalizeTab(c.FormValue("return_to"))
		if entry.currentProject() == nil {
			return renderPage(c, 400, returnTab, entry, "請先選擇專案。", nil, false)
		}
		boardID, err := strconv.Atoi(c.FormValue("board_id"))
		targetBoard := findBoard(entry.scope.boards, boardID)
		if err != nil || boardID <= 0 || targetBoard == nil {
			return renderPage(c, 400, returnTab, entry, "無效的 Board 選擇。", nil, false)
		}
		if blocked, err := guardUnsavedSwitch(c, key, entry, returnTab, pendingSwitch{"/scope/board", "board_id", strconv.Itoa(boardID), targetBoard.Name}); blocked {
			return err
		}
		if err := prefs.saveBoard(entry.accountID, entry.scope.siteID, entry.scope.projectID, boardID); err != nil {
			return renderPage(c, 500, returnTab, entry, "無法保存 Board 偏好。", nil, false)
		}
		store.update(key, func(e *session) {
			e.scope.boardID = boardID
			e.clearViews()
		})
		return c.Redirect().To(tabPath(returnTab))
	})
	app.Get("/login", func(c fiber.Ctx) error {
		state := rand.Text()
		store.issue(c, session{state: state, expires: time.Now().Add(10 * time.Minute)}, "jira_login_"+state, callbackPath)
		q := url.Values{
			"audience": {"api.atlassian.com"}, "scope": {oauthScope}, "prompt": {"consent"},
			"client_id": {p.clientID}, "redirect_uri": {callbackURL}, "state": {state}, "response_type": {"code"},
		}
		return c.Redirect().To("https://auth.atlassian.com/authorize?" + q.Encode())
	})
	app.Get(callbackPath, func(c fiber.Ctx) error {
		state := c.Query("state")
		attemptCookie := "jira_login_" + state
		if !store.consume(c.Cookies(attemptCookie), state) {
			return c.Status(400).Render("home", fiber.Map{"Message": "登入請求無效或已過期，請重新登入。"})
		}
		c.Cookie(&fiber.Cookie{Name: attemptCookie, Path: callbackPath, HTTPOnly: true, SameSite: "Lax", Expires: time.Unix(1, 0)})
		if c.Query("error") != "" {
			return c.Redirect().To("/")
		}
		if c.Query("code") == "" {
			return c.Status(400).Render("home", fiber.Map{"Message": "缺少授權碼，請重新登入。"})
		}
		signedIn, err := p.authorize(c.Context(), c.Query("code"))
		if err != nil {
			return c.Status(502).Render("home", fiber.Map{"Message": "無法取得 Jira 授權或站台清單，請重新登入。"})
		}
		if saved, err := prefs.load(signedIn.accountID); err == nil && saved.LastSiteID != "" && findSite(signedIn.sites, saved.LastSiteID) != nil {
			if sc, _, err := restoreSiteScope(c.Context(), p, prefs, signedIn.accountID, signedIn.token, saved.LastSiteID); err == nil {
				signedIn.scope = sc
			}
		}
		store.issue(c, signedIn, sessionCookie, "/")
		return c.Redirect().To("/")
	})
	return app
}
