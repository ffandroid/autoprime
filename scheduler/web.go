package scheduler

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ffandroid/autoprime/db"
	"github.com/ffandroid/autoprime/services"
)

const (
	retryInterval            = 20 * time.Minute
	minimumStartSpacing      = time.Minute
	maxEpisodesPerSubmission = 1000
)

//go:embed index.html
var pageHTML string

type job struct {
	ID              int64
	TMDB            int64
	Season, Episode int
	Limit, Attempts int
	Next            time.Time
	Status          string
	Phase           string          `json:",omitempty"`
	Posted          map[int]int     `json:",omitempty"`
	PostedIDs       map[string]bool `json:",omitempty"`
}

type dashboard struct {
	Jobs   []dashboardJob
	Now    string
	Totals map[int]int
}

type dashboardJob struct {
	job
	Playlists map[string]services.PlaylistStatus
}

type queue struct {
	nextStart time.Time
	mu        sync.Mutex
	jobs      []job
	path      string
	zone      *time.Location
}

func Serve() error {
	zone, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		return err
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	q := &queue{zone: zone, path: filepath.Join(dir, "autoprime", "schedule.json")}
	if err := os.MkdirAll(filepath.Dir(q.path), 0700); err != nil {
		return err
	}
	data, err := os.ReadFile(q.path)
	if err == nil {
		if err := json.Unmarshal(data, &q.jobs); err != nil {
			return err
		}
		for i := range q.jobs {
			if q.jobs[i].Status == "Running" {
				q.jobs[i].Status = "Interrupted"
				q.jobs[i].Phase = ""
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	page := template.Must(template.New("schedule").Funcs(template.FuncMap{
		"date": func(t time.Time) string { return t.In(zone).Format("02 Jan 2006 · 15:04") },
	}).Parse(pageHTML))
	mux := http.NewServeMux()
	render := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			if err := page.ExecuteTemplate(w, name, q.dashboard()); err != nil {
				log.Print(err)
			}
		}
	}
	mux.HandleFunc("GET /{$}", render("schedule"))
	mux.HandleFunc("GET /schedule/status", render("status"))
	mux.HandleFunc("POST /schedule", q.add)
	mux.HandleFunc("POST /schedule/clear", q.clear)
	mux.HandleFunc("POST /schedule/{id}/reset", q.reset)
	mux.HandleFunc("POST /schedule/{id}/delete", q.delete)
	server := http.Server{
		Addr:              "0.0.0.0:8081",
		Handler:           http.NewCrossOriginProtection().Handler(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	listener, err := net.Listen("tcp4", server.Addr)
	if err != nil {
		return err
	}
	go q.run()
	log.Printf("Episode scheduler listening on %s", listener.Addr())
	return server.Serve(listener)
}

func (q *queue) dashboard() dashboard {
	q.mu.Lock()
	defer q.mu.Unlock()
	data := dashboard{
		Jobs:   make([]dashboardJob, 0, len(q.jobs)),
		Now:    time.Now().In(q.zone).Format("2006-01-02T15:04"),
		Totals: make(map[int]int),
	}
	for _, entry := range q.jobs {
		row := dashboardJob{job: entry}
		for domain, count := range entry.Posted {
			data.Totals[domain] += count
		}
		for key := range entry.PostedIDs {
			videoID, isPlaylist := strings.CutPrefix(key, "34:")
			if !isPlaylist {
				continue
			}
			if status, ok := services.GetPlaylistStatus(videoID); ok {
				if row.Playlists == nil {
					row.Playlists = make(map[string]services.PlaylistStatus)
				}
				row.Playlists[videoID] = status
			}
		}
		data.Jobs = append(data.Jobs, row)
	}
	return data
}

// save replaces the schedule atomically. The caller holds q.mu.
func (q *queue) save(jobs []job) error {
	data, err := json.MarshalIndent(jobs, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(q.path), "schedule-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), q.path); err != nil {
		return err
	}
	q.jobs = jobs
	return nil
}

func (q *queue) add(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid schedule form", http.StatusBadRequest)
		return
	}
	first, err := time.ParseInLocation("2006-01-02T15:04", r.PostForm.Get("first"), q.zone)
	if err != nil {
		http.Error(w, "Enter the date and time of the first run", http.StatusBadRequest)
		return
	}
	limit, err := strconv.Atoi(r.PostForm.Get("limit"))
	if err != nil || limit < 0 {
		http.Error(w, "Retry limit must be zero or a positive integer", http.StatusBadRequest)
		return
	}
	var entries []job
	for i, line := range strings.Split(r.PostForm.Get("episodes"), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 3 {
			http.Error(w, fmt.Sprintf("Line %d must contain TMDB ID, season, and episode", i+1), http.StatusBadRequest)
			return
		}
		tmdb, tmdbErr := strconv.ParseInt(fields[0], 10, 64)
		s, seasonErr := strconv.Atoi(fields[1])
		start, end, valid := episodeRange(fields[2], s)
		if tmdbErr != nil || seasonErr != nil || !valid || tmdb <= 0 || s < 0 {
			http.Error(w, fmt.Sprintf("Invalid episode or range on line %d", i+1), http.StatusBadRequest)
			return
		}
		count := end - start + 1
		if count > maxEpisodesPerSubmission-len(entries) {
			http.Error(w, fmt.Sprintf("Schedule at most %d episodes per submission", maxEpisodesPerSubmission), http.StatusBadRequest)
			return
		}
		for offset := 0; offset < count; offset++ {
			entries = append(entries, job{TMDB: tmdb, Season: s, Episode: start + offset, Limit: limit, Next: first, Status: "Scheduled"})
		}
	}
	if len(entries) == 0 {
		http.Error(w, "Enter at least one episode", http.StatusBadRequest)
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	lastID := time.Now().UnixNano()
	for _, entry := range q.jobs {
		lastID = max(lastID, entry.ID)
	}
	for i := range entries {
		lastID++
		entries[i].ID = lastID
	}
	q.saveAndRedirect(w, r, append(entries, q.jobs...))
}

func episodeRange(value string, season int) (start, end int, valid bool) {
	first, last, isRange := strings.Cut(value, "-")
	if !isRange {
		last = first
	}
	start, startErr := strconv.Atoi(first)
	end, endErr := strconv.Atoi(last)
	isMovie := season == 0 && start == 0 && !isRange
	return start, end, startErr == nil && endErr == nil && (start > 0 || isMovie) && end >= start
}

func (q *queue) clear(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid clear form", http.StatusBadRequest)
		return
	}
	fields := strings.Fields(r.PostForm.Get("command"))
	if len(fields) < 2 || len(fields) > 4 || fields[0] != "clear" {
		http.Error(w, "Use clear all or clear <tmdb_id> [season] [episode or range]", http.StatusBadRequest)
		return
	}
	clearAll := len(fields) == 2 && fields[1] == "all"
	var tmdb int64
	if !clearAll {
		var err error
		tmdb, err = strconv.ParseInt(fields[1], 10, 64)
		if err != nil || tmdb <= 0 {
			http.Error(w, "Invalid TMDB ID", http.StatusBadRequest)
			return
		}
	}
	var season, start, end int
	if len(fields) >= 3 {
		var err error
		season, err = strconv.Atoi(fields[2])
		if err != nil || season < 0 {
			http.Error(w, "Invalid season", http.StatusBadRequest)
			return
		}
	}
	if len(fields) == 4 {
		var valid bool
		start, end, valid = episodeRange(fields[3], season)
		if !valid {
			http.Error(w, "Invalid episode or range", http.StatusBadRequest)
			return
		}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	remaining := make([]job, 0, len(q.jobs))
	for _, entry := range q.jobs {
		if (!clearAll && entry.TMDB != tmdb) || (len(fields) >= 3 && entry.Season != season) ||
			(len(fields) == 4 && (entry.Episode < start || entry.Episode > end)) {
			remaining = append(remaining, entry)
			continue
		}
		if entry.Status == "Running" {
			http.Error(w, "Wait for the matching job to finish before clearing", http.StatusConflict)
			return
		}
	}
	if len(remaining) == len(q.jobs) {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	q.saveAndRedirect(w, r, remaining)
}

func (q *queue) reset(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	q.mu.Lock()
	defer q.mu.Unlock()
	index := q.indexOf(id)
	if err != nil || index < 0 {
		http.NotFound(w, r)
		return
	}
	jobs := append([]job(nil), q.jobs...)
	entry := &jobs[index]
	if entry.Status == "Running" {
		http.Error(w, "Wait for the current run before resetting this episode", http.StatusConflict)
		return
	}
	entry.Attempts = 0
	entry.Status = "Scheduled"
	entry.Next = time.Now()
	q.saveAndRedirect(w, r, jobs)
}

func (q *queue) delete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	q.mu.Lock()
	defer q.mu.Unlock()
	index := q.indexOf(id)
	if err != nil || index < 0 {
		http.NotFound(w, r)
		return
	}
	if q.jobs[index].Status == "Running" {
		http.Error(w, "Wait for the current run before deleting this episode", http.StatusConflict)
		return
	}
	jobs := slices.Delete(slices.Clone(q.jobs), index, index+1)
	q.saveAndRedirect(w, r, jobs)
}

// The caller holds q.mu.
func (q *queue) indexOf(id int64) int {
	return slices.IndexFunc(q.jobs, func(entry job) bool { return entry.ID == id })
}

func (q *queue) saveAndRedirect(w http.ResponseWriter, r *http.Request, jobs []job) {
	if err := q.save(jobs); err != nil {
		log.Print(err)
		http.Error(w, "Could not save schedule", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (q *queue) run() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		for q.runNext(services.GetVideos, services.SubmitVideosWithProgress) {
		}
	}
}

func (q *queue) runNext(lookup func(int64, int, int) []db.Servers, submit func(int64, int, int, []db.Servers, func(int, string) bool, func(int, string))) bool {
	q.mu.Lock()
	now := time.Now()
	if now.Before(q.nextStart) {
		q.mu.Unlock()
		return false
	}
	index := -1
	for i, entry := range q.jobs {
		if entry.Status != "Scheduled" || entry.Next.After(now) {
			continue
		}
		if index < 0 || entry.Next.Before(q.jobs[index].Next) {
			index = i
		}
	}
	if index < 0 {
		q.mu.Unlock()
		return false
	}
	jobs := append([]job(nil), q.jobs...)
	entry := jobs[index]
	entry.Attempts++
	entry.Status = "Running"
	entry.Phase = "Checking providers"
	jobs[index] = entry
	err := q.save(jobs)
	started := time.Now()
	if err == nil {
		q.nextStart = started.Add(minimumStartSpacing)
	}
	q.mu.Unlock()
	if err != nil {
		log.Print(err)
		return false
	}

	servers := lookup(entry.TMDB, entry.Season, entry.Episode)
	if len(servers) > 0 {
		entry.Phase = "Posting videos"
		q.update(entry)
		videoKey := func(domainID int, videoID string) string {
			return strconv.Itoa(domainID) + ":" + videoID
		}
		submit(entry.TMDB, entry.Season, entry.Episode, servers, func(domainID int, videoID string) bool {
			return entry.PostedIDs[videoKey(domainID, videoID)]
		}, func(domainID int, videoID string) {
			// Snapshots share maps with saved jobs, so publish a fresh map for each update.
			counts := make(map[int]int, len(entry.Posted)+1)
			maps.Copy(counts, entry.Posted)
			counts[domainID]++
			entry.Posted = counts
			ids := make(map[string]bool, len(entry.PostedIDs)+1)
			maps.Copy(ids, entry.PostedIDs)
			ids[videoKey(domainID, videoID)] = true
			entry.PostedIDs = ids
			q.update(entry)
		})
	}

	switch {
	case entry.Posted[34] > 0:
		entry.Status = "PrimeVid A posted"
	case entry.Posted[10] > 0 && entry.Posted[14] > 0:
		entry.Status = "Luluvdoo and Vidmoly posted"
	case entry.Attempts > entry.Limit:
		entry.Status = "Retry limit reached"
	default:
		entry.Status = "Scheduled"
		entry.Next = started.Add(retryInterval)
	}
	if entry.Status != "Scheduled" {
		entry.Next = time.Time{}
	}
	entry.Phase = ""
	return q.update(entry)
}

func (q *queue) update(entry job) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	index := q.indexOf(entry.ID)
	if index < 0 {
		return false
	}
	jobs := append([]job(nil), q.jobs...)
	jobs[index] = entry
	if err := q.save(jobs); err != nil {
		log.Print(err)
		// Avoid automatically repeating an external submission after a write failure.
		if entry.Status == "Running" {
			q.jobs[index] = entry
		} else {
			q.jobs[index].Status = "Interrupted"
			q.jobs[index].Phase = ""
		}
		return false
	}
	return true
}
