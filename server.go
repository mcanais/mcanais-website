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
	"mcanais-website/qrcode"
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
	Id                  string       `json:"id"`
	Created             time.Time    `json:"created"`
	LastModified        time.Time    `json:"lastModified"`
	SharedFiles         []SharedFile `json:"files"`
	UniqueNextFileId    int          `json:"-"`
	PendingFilesCounter int          `json:"-"` // Number of files that are currently being uploaded
	JsonRepresentation  string       `json:"-"`
	Mutex               sync.Mutex   `json:"-"`
}

type ShareApp struct {
	ShareSessions        map[string]*ShareSession
	UploadsDirectoryPath string
	RwMutex              sync.RWMutex	
}

const SessionIdCharset = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
const MaxSessions = 5
const MaxFilesPerSession = 10
const MaxFileSize = 10 * (1 << 30) // 10 GiB
const SessionExpirationTime = 10 * time.Minute

var loadedPages map[string]Page

var shareApp ShareApp


func setupShareApp(shareApp *ShareApp) {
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

	go sessionCleanupThread()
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
		return nil, errors.New("max number of sessions reached")
	}

	sessionId := generateSessionId()
	now := time.Now()

	newSession := ShareSession{
		Id: sessionId,
		Created: now,
		LastModified: now,
		SharedFiles: make([]SharedFile, 0, MaxFilesPerSession),
		UniqueNextFileId: 1,
		PendingFilesCounter: 0,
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
	jsonRepresentation := session.JsonRepresentation
	session.Mutex.Unlock()

	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, jsonRepresentation)
}


func handleFileDownloadRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

	session.Mutex.Lock()

    fileId := request.PathValue("fileId")
    fileIdNumber, err := strconv.Atoi(fileId)
    if err != nil || fileIdNumber <= 0 || fileIdNumber >= session.UniqueNextFileId {
		session.Mutex.Unlock()
        http.Error(w, "invalid file", http.StatusBadRequest)
		return
    }

	var file *SharedFile
	for _, f := range session.SharedFiles {
		if f.Id == fileId {
			file = &f
			break
		}
	}

	session.Mutex.Unlock()

	if file == nil {
        http.Error(w, "invalid file", http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.Name}))
	http.ServeFile(w, request, file.Path)
}


func handleFileUploadRequest(w http.ResponseWriter, request *http.Request) {
	session, ok := getShareSession(request.PathValue("sessionId"))
	if !ok {
        http.Error(w, "invalid session", http.StatusNotFound)
		return
	}

    request.Body = http.MaxBytesReader(w, request.Body, MaxFileSize)

	session.Mutex.Lock()
	pendingFilesCount := session.PendingFilesCounter
	if len(session.SharedFiles) + pendingFilesCount >= MaxFilesPerSession {
		session.Mutex.Unlock()
		http.Error(w, "max number of files for this session reached", http.StatusBadRequest)
		return
	}
	newFileId := fmt.Sprintf("%d", session.UniqueNextFileId)
	session.UniqueNextFileId += 1
	session.PendingFilesCounter += 1
	session.Mutex.Unlock()

	fileName := request.URL.Query().Get("name")
	if fileName == "" || len(fileName) > 255 || strings.ContainsAny(fileName, "/\\\x00") || !filepath.IsLocal(fileName) {
		session.Mutex.Lock()
		session.PendingFilesCounter -= 1
		session.Mutex.Unlock()
		http.Error(w, "invalid file name", http.StatusBadRequest)
		return
	}

	filePath := filepath.Join(shareApp.UploadsDirectoryPath, session.Id, newFileId)

    f, err := os.Create(filePath)
    if err != nil {
		session.Mutex.Lock()
		session.PendingFilesCounter -= 1
		session.Mutex.Unlock()
        http.Error(w, "server error", http.StatusInternalServerError)
        return
    }
	defer f.Close()

	bytes, err := io.Copy(f, request.Body)
    if err != nil {
        os.Remove(filePath)
		session.Mutex.Lock()
		session.PendingFilesCounter -= 1
		session.Mutex.Unlock()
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

	session.Mutex.Lock()
	defer session.Mutex.Unlock()

	session.SharedFiles = append(session.SharedFiles, file)
	session.LastModified = now

	b, err := json.Marshal(session)
	if err != nil {
        os.Remove(filePath)
		session.PendingFilesCounter -= 1
		session.SharedFiles = session.SharedFiles[:len(session.SharedFiles)-1]
		http.Error(w, "server error", http.StatusInternalServerError)
		return
	}
	session.JsonRepresentation = string(b)
	session.PendingFilesCounter -= 1

    w.WriteHeader(http.StatusCreated)
}


func handleQrCodeRequest(w http.ResponseWriter, request *http.Request) {
	data := request.URL.Query().Get("data")
	if data == "" {
		http.Error(w, "invalid data to encode", http.StatusBadRequest)
		return
	}

	qrCodeImage, err := qrcode.Generate(data)
	if err != nil {
		http.Error(w, "failed to create qr code", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(qrCodeImage)
}


func sessionCleanupThread() {
	expiredSessionIds := make([]string, 0, MaxSessions)
	for {
		shareApp.RwMutex.Lock()

		for sessionId, session := range shareApp.ShareSessions {
			timeElapsed := time.Since(session.Created)
			if timeElapsed > SessionExpirationTime {
				delete(shareApp.ShareSessions, sessionId)
				expiredSessionIds = append(expiredSessionIds, sessionId)
			}
		}

		shareApp.RwMutex.Unlock()
		
		for _, sessionId := range expiredSessionIds {
			os.RemoveAll(filepath.Join(shareApp.UploadsDirectoryPath, sessionId))
		}

		expiredSessionIds = expiredSessionIds[:0]

		time.Sleep(1 * time.Minute)
	}
}


func main() {
	// Serve Pages
	loadPages()
	http.HandleFunc("GET /{$}", handlePageRequest("home"))
	http.HandleFunc("GET /share", handlePageRequest("share"))
	http.HandleFunc("GET /share/session-not-found", handlePageRequest("sessionNotFound"))
	http.HandleFunc("GET /share/{sessionId}", handlePageRequest("shareSession"))
	http.HandleFunc("GET /qrcode", handlePageRequest("qrCodeGenerator"))

    // Serve Assets
	http.Handle("GET /assets/", http.StripPrefix("/assets/", http.FileServer(http.Dir("./assets"))))

	// QR Code API
	http.HandleFunc("GET /api/qrcode", handleQrCodeRequest)

	setupShareApp(&shareApp)

	server := &http.Server{
		Addr: "localhost:8080",
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Print("Up and running!")
	log.Fatal(server.ListenAndServe())
}
