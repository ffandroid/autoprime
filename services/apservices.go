package services

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ffandroid/autoprime/cfp/cfrepos"
	"github.com/ffandroid/autoprime/db"
	"github.com/ffandroid/autoprime/repos"
)

func GetMovieVideos(tmdb_id int64) []db.Servers {
	var servers []db.Servers
	var pResponse db.PResponse

	baseURL := fmt.Sprintf(
		"https://primesrc.me/api/v1/s?tmdb=%d&type=movie",
		tmdb_id)
	fmt.Println("baseUrl", baseURL)

	ctn, err := GetContent(baseURL)
	if err != nil {
		fmt.Println(err)
		return servers
	}

	fmt.Println("ctn", ctn)
	json.Unmarshal([]byte(ctn), &pResponse)
	servers = pResponse.Servers

	return servers

	/*var formatted bytes.Buffer
	if err := json.Indent(&formatted, []byte(ctn), "", "  "); err != nil {
		fmt.Printf("Invalid JSON response: %v\n", err)
		return pVideos
	}

	filePath := fmt.Sprintf("/Users/mpro/go/src/autoprime/v_%d_%d_%d.json", tmdb_id, s, e)
	if err := os.WriteFile(filePath, formatted.Bytes(), 0600); err != nil {
		fmt.Println(err)
		return pVideos
	}

	fmt.Println(formatted.String())*/
}

func GetEpisodeVideos(tmdb_id int64, s, e int) []db.Servers {
	var servers []db.Servers
	var pResponse db.PResponse

	baseURL := fmt.Sprintf(
		"https://primesrc.me/api/v1/s?tmdb=%d&season=%d&episode=%d&type=tv",
		tmdb_id, s, e,
	)
	fmt.Println("baseUrl", baseURL)

	ctn, err := GetContent(baseURL)
	if err != nil {
		fmt.Println(err)
		return servers
	}

	fmt.Println("ctn", ctn)
	json.Unmarshal([]byte(ctn), &pResponse)
	servers = pResponse.Servers

	return servers

	/*var formatted bytes.Buffer
	if err := json.Indent(&formatted, []byte(ctn), "", "  "); err != nil {
		fmt.Printf("Invalid JSON response: %v\n", err)
		return pVideos
	}

	filePath := fmt.Sprintf("/Users/mpro/go/src/autoprime/v_%d_%d_%d.json", tmdb_id, s, e)
	if err := os.WriteFile(filePath, formatted.Bytes(), 0600); err != nil {
		fmt.Println(err)
		return pVideos
	}

	fmt.Println(formatted.String())*/
}

func GetVideos(tmdb_id int64, s, e int) []db.Servers {
	if s == 0 && e == 0 {
		return GetMovieVideos(tmdb_id)
	}
	return GetEpisodeVideos(tmdb_id, s, e)
}

func AddVideo(tmdb_id int64, s, e int) {
	SubmitVideos(tmdb_id, s, e, GetVideos(tmdb_id, s, e))
}

func SubmitVideos(tmdb_id int64, s, e int, servers []db.Servers) {
	SubmitVideosWithProgress(tmdb_id, s, e, servers, nil, nil)
}

func SubmitVideosWithProgress(tmdb_id int64, s, e int, servers []db.Servers, alreadyPosted func(int, string) bool, posted func(int, string)) {

	for _, video := range servers {
		var domainID int

		switch video.Name {
		case "PrimeVid A":
			domainID = 34
		case "Luluvdoo":
			domainID = 10
		case "Vidmoly":
			domainID = 14
		case "Mixdrop":
			domainID = 6
		case "Vidara":
			domainID = 24
		case "Vinovo":
			domainID = 15

		default:
			continue
		}

		resolved := GetFinalUrl(video.Key, tmdb_id, s, e)
		if videoID := videoIDFromLink(resolved.Link); videoID != "" {
			if alreadyPosted != nil && alreadyPosted(domainID, videoID) {
				continue
			}
			if PostVideo(tmdb_id, s, e, domainID, videoID) && posted != nil {
				posted(domainID, videoID)
			}
		}
		time.Sleep(5 * time.Second)
	}
}

func videoIDFromLink(link string) string {
	link = strings.TrimSpace(link)
	parsed, err := url.Parse(link)
	if err != nil {
		return ""
	}
	if parsed.Host == "" {
		if parsed.Scheme == "" && parsed.Path == link && !strings.Contains(link, "/") {
			return link
		}
		return ""
	}

	videoID := path.Base(parsed.EscapedPath())
	if videoID == "." || videoID == ".." || videoID == "/" {
		return ""
	}
	videoID, err = url.PathUnescape(videoID)
	if err != nil || strings.Contains(videoID, "/") {
		return ""
	}
	if strings.HasPrefix(videoID, "embed-") && strings.HasSuffix(videoID, ".html") {
		videoID = strings.TrimSuffix(strings.TrimPrefix(videoID, "embed-"), ".html")
	}
	return videoID
}

var playlistPosts sync.WaitGroup
var playlistPostMu sync.Mutex
var playlistStatuses sync.Map

type PlaylistStatus struct {
	Event    string `json:"event"`
	ID       string `json:"id"`
	Stage    string `json:"stage"`
	Uploaded int    `json:"uploaded"`
	Reused   int    `json:"reused"`
}

func GetPlaylistStatus(videoID string) (PlaylistStatus, bool) {
	status, ok := playlistStatuses.Load(videoID)
	if !ok {
		return PlaylistStatus{}, false
	}
	return status.(PlaylistStatus), true
}

// WaitForPlaylistPosts lets the one-shot CLI drain its background requests before exiting.
func WaitForPlaylistPosts() {
	playlistPosts.Wait()
}

func PostVideo(tmdb_id int64, s, e, domain_id int, video_id string) bool {
	const origin = "http://v63662:2516"
	const submitURL = origin + "/submit"

	ctype := "tv"
	if s == 0 && e == 0 {
		ctype = "movie"
	}
	form := url.Values{
		"content_type": {ctype},
		"domain_id":    {strconv.Itoa(domain_id)},
		"vid":          {video_id},
		"tmdb_id":      {strconv.FormatInt(tmdb_id, 10)},
		"season":       {strconv.Itoa(s)},
		"episode":      {strconv.Itoa(e)},
	}
	req, err := http.NewRequest(http.MethodPost, submitURL, strings.NewReader(form.Encode()))
	if err != nil {
		fmt.Printf("PostVideo could not build request: %v\n", err)
		return false
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10.15; rv:160.0) Gecko/20100101 Firefox/160.0")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Referer", submitURL)
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	req.Header.Set("Priority", "u=0, i")

	client := &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("PostVideo request failed: %v\n", err)
		return false
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		fmt.Printf("PostVideo received HTTP %s for domain %d\n", resp.Status, domain_id)
		return false
	}
	if domain_id == 34 {
		queuePlaylistPost(client, video_id)
	}
	fmt.Printf("PostVideo %s", video_id)
	return true
}

func queuePlaylistPost(client *http.Client, videoID string) {
	queued := PlaylistStatus{Event: "queued"}
	status, exists := playlistStatuses.LoadOrStore(videoID, queued)
	if exists {
		// Only a failed request can be queued again.
		if status.(PlaylistStatus).Event != "error" || !playlistStatuses.CompareAndSwap(videoID, status, queued) {
			return
		}
	}
	playlistPosts.Go(func() { postToPlaylist(client, videoID) })
}

func postToPlaylist(client *http.Client, videoID string) {
	playlistPostMu.Lock()
	defer playlistPostMu.Unlock()

	status := PlaylistStatus{Event: "starting"}
	playlistStatuses.Store(videoID, status)
	defer func() {
		if status.Event != "done" {
			status.Event = "error"
		}
		playlistStatuses.Store(videoID, status)
	}()

	token := strings.TrimSpace(os.Getenv("PLAYLIST_API_TOKEN"))
	if token == "" {
		fmt.Printf("Playlist creation for video %q requires PLAYLIST_API_TOKEN\n", videoID)
		return
	}

	// The create endpoint streams progress while it rebuilds the playlist.
	streamClient := *client
	streamClient.Timeout = 30 * time.Minute
	playlistURL := "https://vid.1x2.space/api/playlists/34/" + url.PathEscape(videoID) + "/create"
	req, err := http.NewRequest(http.MethodPost, playlistURL, nil)
	if err != nil {
		fmt.Printf("PostVideo could not build playlist request: %v\n", err)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := streamClient.Do(req)
	if err != nil {
		fmt.Printf("PostVideo playlist request failed for video %q: %v\n", videoID, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
		fmt.Printf("PostVideo playlist request for video %q received HTTP %s, response body: %q\n",
			videoID, resp.Status, strings.TrimSpace(string(body)))
		if err != nil {
			fmt.Printf("PostVideo could not read playlist response: %v\n", err)
		}
		return
	}

	decoder := json.NewDecoder(resp.Body)
	for {
		var event PlaylistStatus
		if err := decoder.Decode(&event); err != nil {
			fmt.Printf("Playlist creation for video %q ended before a done event: %v\n", videoID, err)
			return
		}
		switch event.Event {
		case "progress":
			status = event
			playlistStatuses.Store(videoID, status)
			fmt.Printf("Playlist video %q event=progress stage=%q uploaded=%d reused=%d\n",
				videoID, event.Stage, event.Uploaded, event.Reused)
		case "done":
			status = event
			fmt.Printf("Playlist video %q event=done playlist=%q uploaded=%d reused=%d\n",
				videoID, event.ID, event.Uploaded, event.Reused)
			return
		case "error":
			fmt.Printf("Playlist creation returned an error event for video %q\n", videoID)
			return
		}
	}
}

func GetFinalUrl(key string, tmdb_id int64, s, e int) db.PVideoInfo {
	pVideoInfo := repos.FindPVideoInfo(key)
	if pVideoInfo.Link != "" {
		fmt.Println("Get", key, "=>", pVideoInfo.Link, " in DB")
		return pVideoInfo
	}
	tailscaleIP := strings.TrimSpace(os.Getenv("TAILSCALE_IP"))
	if net.ParseIP(tailscaleIP) == nil {
		fmt.Println("GetFinalUrl requires TAILSCALE_IP to be a valid IP address")
		return pVideoInfo
	}
	cf := cfrepos.FindCFClearanceByHostname("v62203")
	cookie := cf.Clearance
	ua := cf.UserAgent

	murl := fmt.Sprintf("https://primesrc.me/api/v1/l?key=%s", key)
	fmt.Printf(`
	curl --proxy socks5://%s:1080 -H "cookie: %s" -H "User-Agent: %s" "%s"
	`, tailscaleIP, cookie, ua, murl)

	req, err := http.NewRequest("GET", murl, nil)
	if err != nil {
		fmt.Println("err", err)
		return pVideoInfo
	}
	tr := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{
			Scheme: "socks5",
			Host:   net.JoinHostPort(tailscaleIP, "1080"),
		}),
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // Disable certificate verification
		},
	}
	//fc, err := os.ReadFile("/Users/mpro/go/src/autoprime/cookie.txt")
	//cookie := string(fc)

	//req.Header.Set("Referer", "https://primewire.mov/")
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cookie", cookie)

	client := http.Client{
		Transport: tr,
		Timeout:   60 * time.Second, // Set timeout for 10 seconds
	}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Printf("GetFinalUrl request failed: %v\n", err)
		return pVideoInfo
	}
	defer resp.Body.Close()
	bctn, err := io.ReadAll(resp.Body)
	fmt.Println(string(bctn))
	if err != nil {
		return pVideoInfo
	}
	json.Unmarshal(bctn, &pVideoInfo)
	if pVideoInfo.Link != "" {
		pVideoInfo.ID = key
		pVideoInfo.TmdbD = tmdb_id
		pVideoInfo.Season = s
		pVideoInfo.Episode = e
	}

	if pVideoInfo.Link != "" {
		repos.SavePVideoInfo(pVideoInfo)
		fmt.Println("Save", key, "=>", pVideoInfo.Link, " in DB")
	}
	return pVideoInfo

}

func GetContent(url string) (string, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return "", err
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, // Disable certificate verification
		},
	}

	req.Header.Set("Referer", "https://primewire.mov/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	client := http.Client{
		Transport: tr,
		Timeout:   60 * time.Second, // Set timeout for 10 seconds
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	bctn, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	return string(bctn), nil
}
