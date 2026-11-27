package scheduler

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ffandroid/autoprime/db"
	"github.com/ffandroid/autoprime/services"
)

const retryInterval = 20 * time.Minute

//go:embed index.html
var pageHTML string

type job struct {
	ID              int
	TMDB            int64
	Season, Episode int
	Limit, Attempts int
	Next            time.Time
	Status          string
}

type queue struct {
	mu   sync.Mutex
	jobs []job
	path string
	zone *time.Location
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
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	page := template.Must(template.New("schedule").Funcs(template.FuncMap{
		"date": func(t time.Time) string { return t.In(zone).Format("02 Jan 2006 · 15:04") },
	}).Parse(pageHTML))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		q.mu.Lock()
		jobs := append([]job(nil), q.jobs...)
		q.mu.Unlock()
		if err := page.Execute(w, struct {
			Jobs []job
			Now  string
		}{jobs, time.Now().In(zone).Format("2006-01-02T15:04")}); err != nil {
			log.Print(err)
		}
	})
	mux.HandleFunc("POST /schedule", q.add)
	mux.HandleFunc("POST /schedule/{id}/reset", q.reset)
	server := http.Server{
		Addr:              "127.0.0.1:8080",
		Handler:           http.NewCrossOriginProtection().Handler(mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	go q.run()
	log.Print("Episode scheduler available at http://127.0.0.1:8080")
	return server.Serve(listener)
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
		e, episodeErr := strconv.Atoi(fields[2])
		if tmdbErr != nil || seasonErr != nil || episodeErr != nil || tmdb <= 0 || s < 0 || e <= 0 {
			http.Error(w, fmt.Sprintf("Invalid episode on line %d", i+1), http.StatusBadRequest)
			return
		}
		entries = append(entries, job{TMDB: tmdb, Season: s, Episode: e, Limit: limit, Next: first, Status: "Scheduled"})
	}
	if len(entries) == 0 {
		http.Error(w, "Enter at least one episode", http.StatusBadRequest)
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	jobs := append([]job(nil), q.jobs...)
	for _, entry := range entries {
		entry.ID = len(jobs) + 1
		jobs = append(jobs, entry)
	}
	q.saveAndRedirect(w, r, jobs)
}

func (q *queue) reset(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != nil || id < 1 || id > len(q.jobs) {
		http.NotFound(w, r)
		return
	}
	jobs := append([]job(nil), q.jobs...)
	entry := &jobs[id-1]
	if entry.Status == "Running" {
		http.Error(w, "Wait for the current run before resetting this episode", http.StatusConflict)
		return
	}
	entry.Attempts = 0
	entry.Status = "Scheduled"
	entry.Next = time.Now()
	q.saveAndRedirect(w, r, jobs)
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
		for q.runNext(services.GetEpisodeVideos, services.SubmitVideos) {
		}
	}
}

func (q *queue) runNext(lookup func(int64, int, int) []db.Servers, submit func(int64, int, int, []db.Servers)) bool {
	q.mu.Lock()
	index := -1
	for i, entry := range q.jobs {
		if entry.Status != "Scheduled" || entry.Next.After(time.Now()) {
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
	jobs[index] = entry
	err := q.save(jobs)
	q.mu.Unlock()
	if err != nil {
		log.Print(err)
		return false
	}

	started := time.Now()
	servers := lookup(entry.TMDB, entry.Season, entry.Episode)
	var luluvdoo, vidmoly bool
	for _, server := range servers {
		switch server.Name {
		case "Luluvdoo":
			luluvdoo = true
		case "Vidmoly":
			vidmoly = true
		}
	}

	switch {
	case luluvdoo && vidmoly:
		submit(entry.TMDB, entry.Season, entry.Episode, servers)
		entry.Status = "Submission attempted"
	case entry.Attempts > entry.Limit:
		entry.Status = "Retry limit reached"
	default:
		entry.Status = "Scheduled"
		entry.Next = started.Add(retryInterval)
	}
	if entry.Status != "Scheduled" {
		entry.Next = time.Time{}
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	jobs = append([]job(nil), q.jobs...)
	jobs[index] = entry
	if err := q.save(jobs); err != nil {
		log.Print(err)
		// Avoid automatically repeating an external submission after a write failure.
		q.jobs[index].Status = "Interrupted"
		return false
	}
	return true
}
