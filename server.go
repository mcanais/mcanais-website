package main

import (
    "fmt"
    "os" 
	"io"
	"io/fs"
	"net/http"
	"log"
	"strings"
	"strconv"
	"crypto/rand"
	"math/big"
	"time"
	"sync"
	"errors"
	"path/filepath"
	"mime"
	"encoding/json"
	"share-app/qrcode"
)

type Page struct {
    Name    string
    Content []byte
}

type SharedFile struct {
	Id        string    `json:"id"`
	Name      string    `json:"name"`
	Size      uint64    `json:"size"`
	Published time.Time `json:"published"` 
	Path      string    `json:"-"`
}

type ShareSession struct {
	Id                 string       `json:"id"`
	Created            time.Time    `json:"created"`
	LastModified       time.Time    `json:"lastModified"`
	SharedFiles        []SharedFile `json:"files"`
	JsonRepresentation string       `json:"-"`
	QrCodeImage        []byte       `json:"-"`
	Mutex              sync.Mutex   `json:"-"`
}

type ShareApp struct {
	ShareSessions        map[string]*ShareSession
	UploadsDirectoryPath string
	RwMutex              sync.RWMutex	
}

const BaseUrl = "https://mcanais.com/share/"
const SessionIdCharset = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
const MaxSessions = 5
const MaxFilesPerSession = 10
const MaxFileSize = 10 * (1 << 30)    // 10 GiB
const SessionExpirationTime = 10 * 60 // 10 minutes

var loadedPages map[string]Page

var shareApp ShareApp


func runShareApp(shareApp *ShareApp) {
	shareApp.ShareSessions = make(map[string]*ShareSession)

	directoryPath, err := os.MkdirTemp("", "share-uploads-*")
	if err != nil {
		log.Fatal(err)
	}

	shareApp.UploadsDirectoryPath = directoryPath

	// API
	http.HandleFunc("POST /api/share/create-session", handleCreateShareSessionRequest)
	http.HandleFunc("GET /api/share/session/{sessionId}", handleGetSessionRequest)
	http.HandleFunc("GET /api/share/session/{sessionId}/download/{fileId}", handleFileDownloadRequest)
	http.HandleFunc("POST /api/share/session/{sessionId}/upload", handleFileUploadRequest)
	http.HandleFunc("GET /api/share/session/{sessionId}/qrcode", handleQrCodeRequest)

	// Serve Pages
	loadPages()
	http.HandleFunc("GET /{$}", handlePageRequest("home"))
	http.HandleFunc("GET /share", handlePageRequest("share"))
	http.HandleFunc("GET /share/session-not-found", handlePageRequest("sessionNotFound"))
	http.HandleFunc("GET /share/{sessionId}", handlePageRequest("shareSession"))

    // Serve Assets
	http.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir("./assets"))))

	go sessionCleanupThread()

	log.Print("Up and running!")
	log.Fatal(http.ListenAndServe(":8080", nil))
}


func cleanupShareApp(shareApp *ShareApp) {
	os.RemoveAll(shareApp.UploadsDirectoryPath)
}


func generateSessionId() string {
    b := make([]byte, 6)
    
	for {
		max := big.NewInt(int64(len(SessionIdCharset)))
		for i := range b {
			idx, _ := rand.Int(rand.Reader, max)
			b[i] = SessionIdCharset[idx.Int64()]
		}

		s := string(b)
		_, ok := shareApp.ShareSessions[s]

		if !ok {
			return s
		}
	}
}


func createShareSession() (*ShareSession, error) {
	shareApp.RwMutex.Lock()
	defer shareApp.RwMutex.Unlock()

	if len(shareApp.ShareSessions) >= MaxSessions {
		shareApp.RwMutex.RUnlock()
		return nil, errors.New("max number of sessions reached")
	}

	sessionId := generateSessionId()
	now := time.Now()

	newSession := ShareSession{
		Id: sessionId,
		Created: now,
		LastModified: now,
		SharedFiles: make([]SharedFile, 0, MaxFilesPerSession),
	}

	b, err := json.Marshal(&newSession)
	if err != nil {
		return nil, errors.New("failed to create json representation")
	}
	newSession.JsonRepresentation = string(b)

	err = os.Mkdir(filepath.Join(shareApp.UploadsDirectoryPath, sessionId), 0755)
	if err != nil {
		return nil, errors.New("failed to create session files directory")
	}

	qrCodeImage, err := qrcode.Generate(BaseUrl + sessionId)
	if err != nil {
		return nil, errors.New("failed to create session qr code")
	}
	newSession.QrCodeImage = qrCodeImage

	shareApp.ShareSessions[sessionId] = &newSession

	return &newSession, nil
}


func getShareSession(sessionId string) (*ShareSession, bool) {
	shareApp.RwMutex.RLock()
	defer shareApp.RwMutex.RUnlock()

	session, ok := shareApp.ShareSessions[sessionId]
	return session, ok
}


func loadPages() {
	loadedPages = make(map[string]Page)

	fileSystem := os.DirFS("pages")
	entries, err := fs.ReadDir(fileSystem, ".")

	if err != nil {
		log.Fatal(err)
	}

	for _, entry := range entries {
		baseName := entry.Name()

		pageName := strings.TrimSuffix(baseName, ".html")
		pageContent, err := fs.ReadFile(fileSystem, baseName)

		if err != nil {
			log.Fatal(err)
		}

		loadedPages[pageName] = Page{ Name: pageName, Content: pageContent }
	}
}


func handlePageRequest(pageName string) func (w http.ResponseWriter, request *http.Request) {
	page, ok := loadedPages[pageName]

	if !ok {
		log.Fatal("No page named \"", pageName, "\". Could not create http route")
		return nil
	}
	pageContent := string(page.Content)

	return func (w http.ResponseWriter, request *http.Request) {
		fmt.Fprint(w, pageContent)
	}
}


func handleCreateShareSessionRequest(w http.ResponseWriter, request *http.Request) {
	session, err := createShareSession()

	if err != nil {
		// If it failed to create a session go back to the create session page
		http.Redirect(w, request, "/share", http.StatusFound)
		return
	}

	http.Redirect(w, request, fmt.Sprintf("/share/%s", session.Id), http.StatusFound)
}


func handleGetSessionRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

	session.Mutex.Lock()
	defer session.Mutex.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Last-Modified", session.LastModified.UTC().Format(http.TimeFormat))
    w.WriteHeader(http.StatusOK)
	io.WriteString(w, session.JsonRepresentation)
}


func handleFileDownloadRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

	session.Mutex.Lock()

    fileId, err := strconv.Atoi(request.PathValue("fileId"))
    if err != nil || fileId <= 0 || fileId > len(session.SharedFiles) {
		session.Mutex.Unlock()
        http.Error(w, "invalid file", http.StatusBadRequest)
		return
    }

	file := &session.SharedFiles[fileId - 1]
	name := file.Name
	path := file.Path

	session.Mutex.Unlock()

	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))

	http.ServeFile(w, request, path)
}


func handleFileUploadRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

    request.Body = http.MaxBytesReader(w, request.Body, MaxFileSize)

	session.Mutex.Lock()
	defer session.Mutex.Unlock()

	if len(session.SharedFiles) >= MaxFilesPerSession {
		http.Error(w, "max number of files for this session reached", http.StatusBadRequest)
		return
	}

	fileName := request.URL.Query().Get("name")
	if fileName == "" || len(fileName) > 255 || strings.ContainsAny(fileName, "/\\\x00") || !filepath.IsLocal(fileName) {
		http.Error(w, "invalid file name", http.StatusBadRequest)
		return
	}

	newFileId := fmt.Sprintf("%d", len(session.SharedFiles) + 1)
	filePath := filepath.Join(shareApp.UploadsDirectoryPath, session.Id, fileName)

    f, err := os.Create(filePath)
    if err != nil {
        http.Error(w, "server error", http.StatusInternalServerError)
        return
    }
	defer f.Close()

	bytes, err := io.Copy(f, request.Body)
    if err != nil {
        os.Remove(filePath)
        http.Error(w, "upload failed", http.StatusBadRequest)
        return
    }

	now := time.Now()

	file := SharedFile{
		Id: newFileId,
		Name: fileName,
		Size: uint64(bytes),
		Published: now,
		Path: filePath,
	}

	session.SharedFiles = append(session.SharedFiles, file)
	session.LastModified = now

	b, err := json.Marshal(session)
	if err != nil {
        os.Remove(filePath)
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	session.JsonRepresentation = string(b)

    w.WriteHeader(http.StatusCreated)
}


func handleQrCodeRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

	w.Write(session.QrCodeImage)
}


func sessionCleanupThread() {
	for {
		shareApp.RwMutex.Lock()

		for sessionId, session := range shareApp.ShareSessions {
			if time.Since(session.Created) > SessionExpirationTime * time.Second {
				os.RemoveAll(filepath.Join(shareApp.UploadsDirectoryPath, sessionId))
				delete(shareApp.ShareSessions, sessionId)
			}
		}

		shareApp.RwMutex.Unlock()

		time.Sleep(1 * time.Minute)
	}
}


func main() {
	runShareApp(&shareApp)
	defer cleanupShareApp(&shareApp)
}
