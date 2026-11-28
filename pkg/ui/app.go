package ui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"time"

	"ftu/internal/connectivity"
	"ftu/internal/discovery"
	"ftu/internal/protocol"
	"ftu/internal/transfer"
	"ftu/internal/transport"

	"github.com/quic-go/quic-go"
	wailsruntime "github.com/wailsapp/wails/v2/pkg/runtime"
)

// App is the central Wails application struct handling IPC bindings and state.
type App struct {
	ctx        context.Context
	mu         sync.Mutex
	conn       *net.UDPConn
	myToken    string
	myPrivKey  ed25519.PrivateKey
	peerPubKey *ed25519.PublicKey
	quicConn   *quic.Conn
	// Pairing gate (F-03): the QUIC session exists after the handshake, but no stream is accepted
	// and no file can be sent until BOTH users have compared the fingerprint and this side's user
	// confirmed it. Guarded by mu.
	awaitingConfirm bool
	confirmed       bool
	pendingAddr     string
	pendingRttMs    int64
	// sendable holds the files the user picked in the native dialog. The renderer is not trusted
	// to name arbitrary paths: InspectFile/SendSelectedFile/OpenFolder only act on these.
	sendable      []string
	downloadDir   string
	offer         *pendingOffer // the single offer waiting for the user's decision (guarded by mu)
	receiving     bool          // true while an accepted offer is being received (guarded by mu)
	cancelConnect context.CancelFunc
	connectDone   chan struct{} // closed when the latest connect goroutine has fully finished
	connectMu     sync.Mutex
	emitter       func(event string, data ...any) // nil in production: events go through the Wails runtime
}

// NewApp creates a new App instance.
// pendingOffer is one incoming transfer request waiting for the user.
type pendingOffer struct {
	id       string
	decision chan bool // cap 1; written at most once
	decided  bool      // guarded by App.mu
}

func newOfferID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func NewApp() *App {
	downloadDir := ""
	if usr, err := user.Current(); err == nil {
		downloads := filepath.Join(usr.HomeDir, "Downloads")
		if _, err := os.Stat(downloads); err == nil {
			downloadDir = downloads
		} else {
			downloadDir = usr.HomeDir
		}
	} else {
		downloadDir = "."
	}

	return &App{
		downloadDir: downloadDir,
	}
}

// startup is invoked by Wails when the runtime is ready. It is unexported on purpose: Wails binds
// every exported method of the bound struct, i.e. makes it callable from the renderer.
func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
}

// shutdown is invoked by Wails when the application is closing (unexported, see startup).
func (a *App) shutdown(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.awaitingConfirm, a.confirmed = false, false
	if a.quicConn != nil {
		_ = a.quicConn.CloseWithError(0, "Application shutdown")
		a.quicConn = nil
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
}

// GetMyToken initializes the UDP socket and retrieves or generates the local signaling token.
func (a *App) GetMyToken() (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.myToken != "" && a.conn != nil {
		return a.myToken, nil
	}

	a.emit(EventConnectionState, ConnectionStateDTO{
		State:  "discovery",
		Detail: "Resolving STUN and preparing local keys...",
	})

	conn, err := transport.ListenUDPSocket()
	if err != nil {
		a.emit(EventConnectionState, ConnectionStateDTO{State: "error", Detail: err.Error()})
		return "", err
	}
	token, privKey := discovery.CreateKey(conn)

	a.conn = conn
	a.myToken = token
	a.myPrivKey = privKey

	a.emit(EventConnectionState, ConnectionStateDTO{
		State:  "ready",
		Detail: "Signaling token ready to share",
	})

	return token, nil
}

// GetLocalToken retrieves or generates the local signaling token via STUN.
func (a *App) GetLocalToken() (string, error) {
	return a.GetMyToken()
}

// CancelConnection interrupts any in-progress UDP hole punching or handshake.
func (a *App) CancelConnection() error {
	a.connectMu.Lock()
	if a.cancelConnect != nil {
		a.cancelConnect()
		a.cancelConnect = nil
	}
	a.connectMu.Unlock()

	a.emit(EventConnectionFailed, ConnectionFailedDTO{
		Reason: "Ligação cancelada pelo utilizador",
	})
	a.emit(EventConnectionState, ConnectionStateDTO{
		State:  "ready",
		Detail: "Tentativa de ligação cancelada",
	})

	return nil
}

// ConnectPeer initiates UDP hole punching and QUIC handshake with the remote peer asynchronously.
func (a *App) ConnectPeer(peerToken string) error {
	a.mu.Lock()
	if a.conn == nil || a.myToken == "" {
		a.mu.Unlock()
		_, err := a.GetMyToken()
		if err != nil {
			return fmt.Errorf("failed to initialize local connection: %w", err)
		}
		a.mu.Lock()
	}

	conn := a.conn
	privKey := a.myPrivKey
	a.mu.Unlock()

	peerToken = discovery.CleanToken(peerToken)
	if len(peerToken) <= 12 {
		return fmt.Errorf("invalid token length: must be longer than 12 characters")
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.connectMu.Lock()
	if a.cancelConnect != nil {
		a.cancelConnect()
	}
	a.cancelConnect = cancel
	a.mu.Lock()
	a.awaitingConfirm, a.confirmed = false, false
	a.mu.Unlock()
	prevDone := a.connectDone // the superseded attempt (cancelled above) must finish first
	done := make(chan struct{})
	a.connectDone = done
	a.connectMu.Unlock()

	a.emit(EventConnectionState, ConnectionStateDTO{
		State:  "hole_punching",
		Detail: "Decoding token and starting UDP Hole Punching...",
	})

	go func() {
		defer close(done)
		if prevDone != nil {
			<-prevDone
		}
		tok, err := discovery.ParseToken(peerToken, time.Now())
		if err != nil {
			a.emit(EventConnectionFailed, ConnectionFailedDTO{
				Reason: fmt.Sprintf("Token inválido: %v", err),
			})
			a.emit(EventConnectionState, ConnectionStateDTO{
				State:  "error",
				Detail: fmt.Sprintf("Token inválido: %v", err),
			})
			return
		}

		peerPubKey := &tok.PublicKey
		peerLocalIPV4, peerRemoteIPV4, peerPublicIPV6 := tok.Local, tok.Stun, tok.IPv6
		a.mu.Lock()
		a.peerPubKey = peerPubKey
		a.mu.Unlock()

		punchCh := connectivity.UDPHolePunchContext(ctx, conn, peerLocalIPV4, peerRemoteIPV4, peerPublicIPV6, &privKey, peerPubKey)

		var punchResult connectivity.HolePunchResult
		// The punch stops by itself when ctx is cancelled; waiting for its verdict guarantees the
		// socket has no reader left before a new attempt can start.
		punchResult = <-punchCh
		if ctx.Err() != nil {
			a.emit(EventConnectionFailed, ConnectionFailedDTO{
				Reason: "Ligação cancelada pelo utilizador",
			})
			return
		}

		if punchResult.Err != nil {
			a.emit(EventConnectionFailed, ConnectionFailedDTO{
				Reason: fmt.Sprintf("Falha no Hole Punch: %v", punchResult.Err),
			})
			a.emit(EventConnectionState, ConnectionStateDTO{
				State:  "error",
				Detail: fmt.Sprintf("Falha no Hole Punch: %v", punchResult.Err),
			})
			return
		}

		a.emit(EventConnectionState, ConnectionStateDTO{
			State:  "upgrading",
			Detail: fmt.Sprintf("Hole punch com sucesso (%v). Upgrading para QUIC...", punchResult.Rtt),
			RttMs:  punchResult.Rtt.Milliseconds(),
		})

		quicConn, err := transport.QuicUpgradeCandidates(ctx, conn, punchResult.Candidates, &privKey, peerPubKey)
		if err != nil {
			a.emit(EventConnectionFailed, ConnectionFailedDTO{
				Reason: fmt.Sprintf("Falha no upgrade QUIC: %v", err),
			})
			a.emit(EventConnectionState, ConnectionStateDTO{
				State:  "error",
				Detail: fmt.Sprintf("Falha no upgrade QUIC: %v", err),
			})
			return
		}

		// A newer ConnectPeer/CancelConnection/Disconnect may have superseded this attempt.
		a.mu.Lock()
		if ctx.Err() != nil {
			a.mu.Unlock()
			_ = quicConn.CloseWithError(0, "connection attempt superseded")
			return
		}
		if a.quicConn != nil {
			_ = a.quicConn.CloseWithError(0, "replaced by a new connection")
		}
		a.quicConn = quicConn
		a.mu.Unlock()

		// The session is up but NOT trusted yet: both users must compare this fingerprint (it covers
		// both identity keys) and confirm. Until then no stream is accepted and nothing is sent.
		fingerprint := discovery.PairingFingerprint(privKey.Public().(ed25519.PublicKey), *peerPubKey)
		a.mu.Lock()
		a.awaitingConfirm = true
		a.confirmed = false
		a.pendingAddr = quicConn.RemoteAddr().String()
		a.pendingRttMs = punchResult.Rtt.Milliseconds()
		a.mu.Unlock()

		detail := "Compare the fingerprint with your peer (by voice or another channel) and confirm only if it is identical."
		if tok.Version < 2 {
			detail += " Your peer uses an older app version (legacy token): the comparison is the only protection."
		}
		a.emit(EventConnectionState, ConnectionStateDTO{
			State:       "awaiting_confirmation",
			Detail:      detail,
			RttMs:       punchResult.Rtt.Milliseconds(),
			Fingerprint: fingerprint,
		})

		// If the peer vanishes while the user is still comparing, say so.
		go func() {
			<-quicConn.Context().Done()
			a.mu.Lock()
			waiting := a.awaitingConfirm && a.quicConn == quicConn
			if waiting {
				a.awaitingConfirm = false
				a.quicConn = nil
			}
			a.mu.Unlock()
			if waiting {
				a.emit(EventConnectionFailed, ConnectionFailedDTO{Reason: "The peer disconnected before the pairing was confirmed"})
				a.emit(EventConnectionState, ConnectionStateDTO{State: "error", Detail: "Peer disconnected"})
			}
		}()
	}()

	return nil
}

// ConfirmPeerFingerprint records the user's verdict on the pairing fingerprint. Only a "match"
// opens the data channel (events, receiving and sending); a mismatch tears the session down. The
// backend enforces this: the renderer cannot skip the step, because SendSelectedFile and the
// stream acceptor both check the state set here.
func (a *App) ConfirmPeerFingerprint(match bool) error {
	a.mu.Lock()
	if !a.awaitingConfirm || a.quicConn == nil {
		a.mu.Unlock()
		return fmt.Errorf("no pairing is waiting for confirmation")
	}
	a.awaitingConfirm = false
	if !match {
		conn := a.quicConn
		a.quicConn = nil
		a.mu.Unlock()
		_ = conn.CloseWithError(0, "pairing refused by the user")
		a.emit(EventConnectionFailed, ConnectionFailedDTO{Reason: "Pairing refused: the fingerprints did not match. Do not share files with this peer; create new tokens and try again."})
		a.emit(EventConnectionState, ConnectionStateDTO{State: "error", Detail: "Pairing refused: fingerprints did not match"})
		return nil
	}
	a.confirmed = true
	addr, rtt := a.pendingAddr, a.pendingRttMs
	a.mu.Unlock()

	a.emit(EventConnectionSuccess, ConnectionSuccessDTO{Addr: addr, RttMs: rtt})
	a.emit(EventConnectionState, ConnectionStateDTO{State: "connected", Detail: fmt.Sprintf("Conectado a %s", addr), RttMs: rtt})
	go a.startReceiverLoop()
	return nil
}

// Disconnect cleanly shuts down the active connection and socket.
func (a *App) Disconnect() error {
	a.connectMu.Lock()
	if a.cancelConnect != nil {
		a.cancelConnect()
		a.cancelConnect = nil
	}
	a.connectMu.Unlock()

	a.mu.Lock()
	defer a.mu.Unlock()

	a.awaitingConfirm, a.confirmed = false, false
	if a.quicConn != nil {
		_ = a.quicConn.CloseWithError(0, "Disconnected by user")
		a.quicConn = nil
	}
	if a.conn != nil {
		_ = a.conn.Close()
		a.conn = nil
	}
	a.myToken = ""

	a.emit(EventConnectionState, ConnectionStateDTO{
		State:  "idle",
		Detail: "Disconnected",
	})
	return nil
}

// SelectFileNative opens the native OS file picker and extracts file metadata.
func (a *App) SelectFileNative() (*FileInfoDTO, error) {
	filePath, err := wailsruntime.OpenFileDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Select File to Send",
	})
	if err != nil || filePath == "" {
		return nil, err
	}

	a.allowSendPath(filePath)
	return a.InspectFile(filePath)
}

const maxSendablePaths = 64

// canonicalPath returns an absolute, cleaned path ("" if it cannot be made absolute).
func canonicalPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}

// allowSendPath remembers a path the user selected through a native dialog.
func (a *App) allowSendPath(p string) {
	c := canonicalPath(p)
	if c == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, existing := range a.sendable {
		if existing == c {
			return
		}
	}
	if len(a.sendable) >= maxSendablePaths {
		a.sendable = a.sendable[1:]
	}
	a.sendable = append(a.sendable, c)
}

func (a *App) isSendable(p string) bool {
	c := canonicalPath(p)
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, existing := range a.sendable {
		if c != "" && existing == c {
			return true
		}
	}
	return false
}

var errPathNotSelected = fmt.Errorf("that file was not selected through the file dialog")

// InspectFile inspects a file the user picked in the native dialog and calculates its SHA256
// checksum and metadata. Any other path is refused.
func (a *App) InspectFile(filePath string) (*FileInfoDTO, error) {
	if !a.isSendable(filePath) {
		return nil, errPathNotSelected
	}
	file, stats, hash, err := transfer.SelectFileToSend(filePath)
	if err != nil {
		return nil, err
	}
	_ = file.Close()

	return &FileInfoDTO{
		Path: filePath,
		Name: stats.Name(),
		Size: stats.Size(),
		Hash: hash,
	}, nil
}

// SelectDownloadDirectory opens the native directory dialog to choose where received files are saved.
func (a *App) SelectDownloadDirectory() (string, error) {
	dir, err := wailsruntime.OpenDirectoryDialog(a.ctx, wailsruntime.OpenDialogOptions{
		Title: "Select Download Directory",
	})
	if err != nil || dir == "" {
		return a.downloadDir, err
	}

	a.mu.Lock()
	a.downloadDir = dir
	a.mu.Unlock()

	return dir, nil
}

// GetDownloadDirectory returns the currently configured download folder.
func (a *App) GetDownloadDirectory() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.downloadDir
}

// SendSelectedFile sends the selected file to the connected peer over QUIC.
func (a *App) SendSelectedFile(filePath string) error {
	if !a.isSendable(filePath) {
		return errPathNotSelected
	}
	a.mu.Lock()
	conn := a.quicConn
	confirmed := a.confirmed
	a.mu.Unlock()

	if conn == nil {
		return fmt.Errorf("no active peer connection")
	}
	if !confirmed {
		return fmt.Errorf("the pairing fingerprint has not been confirmed")
	}

	file, stats, hash, err := transfer.SelectFileToSend(filePath)
	if err != nil {
		return fmt.Errorf("failed to open file: %w", err)
	}
	defer file.Close()

	a.emit(EventTransferStatus, "requesting")

	controlStream, err := conn.OpenStreamSync(context.Background())
	if err != nil {
		return fmt.Errorf("failed to open QUIC control stream: %w", err)
	}
	defer controlStream.Close()

	err = protocol.SendMetaDataRequest(stats, hash, controlStream)
	if err != nil {
		return fmt.Errorf("failed to send metadata request: %w", err)
	}

	a.emit(EventTransferStatus, "waiting_approval")

	response, err := protocol.ReceiveMetadataResponse(controlStream)
	if err != nil {
		return fmt.Errorf("failed to receive metadata response: %w", err)
	}

	if response.Status != protocol.StatusOK && response.Status != protocol.StatusContinue {
		a.emit(EventTransferStatus, "rejected")
		return fmt.Errorf("transfer rejected by peer (status: %d)", response.Status)
	}

	a.emit(EventTransferStatus, "transferring")
	a.emit(EventTransferProgress, TransferProgressDTO{
		BytesTransferred: 0,
		TotalBytes:       stats.Size(),
		Percentage:       0,
	})

	startTime := time.Now()
	err = transfer.SendFile(file, conn, a.newProgressEmitter(stats.Size()))
	if err != nil {
		a.emit(EventTransferError, TransferErrorDTO{
			Code:    "SEND_FAILED",
			Message: err.Error(),
		})
		return fmt.Errorf("error during file streaming: %w", err)
	}

	a.emit(EventTransferStatus, "verifying")

	finalStatus, err := protocol.ReceiveMetadataResponse(controlStream)
	if err != nil {
		return fmt.Errorf("failed to receive integrity verification: %w", err)
	}

	if finalStatus.Status != protocol.StatusOK {
		a.emit(EventTransferError, TransferErrorDTO{
			Code:    "INTEGRITY_FAILED",
			Message: "Peer reported checksum verification failure",
		})
		return fmt.Errorf("peer reported integrity verification failure")
	}

	elapsed := time.Since(startTime).Seconds()
	if elapsed <= 0 {
		elapsed = 0.001
	}
	speedMBs := float64(stats.Size()) / (1024 * 1024 * elapsed)

	a.emit(EventTransferProgress, TransferProgressDTO{
		BytesTransferred: stats.Size(),
		TotalBytes:       stats.Size(),
		Percentage:       100,
		SpeedMBs:         speedMBs,
		EtaSeconds:       0,
	})

	a.emit(EventTransferCompleted, TransferCompletedDTO{
		FileName:     stats.Name(),
		DestPath:     filePath,
		FileSize:     stats.Size(),
		DurationSec:  elapsed,
		SpeedMBs:     speedMBs,
		HashVerified: true,
	})

	return nil
}

// RespondIncomingTransfer records the user's decision for ONE specific offer. offerID is the
// identifier the backend put in the transfer:incoming event: a decision for any other (stale,
// unknown or already answered) offer is refused, so a late or duplicated click can never approve a
// file the user did not see.
func (a *App) RespondIncomingTransfer(offerID string, accept bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	o := a.offer
	if o == nil || o.decided || subtle.ConstantTimeCompare([]byte(o.id), []byte(offerID)) != 1 {
		return fmt.Errorf("no pending incoming transfer with that id")
	}
	o.decided = true
	o.decision <- accept // buffered (cap 1) and written once, never blocks
	return nil
}

// OpenFolder opens, in the native file manager, the folder of a file the app itself produced or
// consumed: something inside the download directory, or next to a file the user selected to send.
// Anything else (URLs, URI schemes, relative or non-existent paths, other directories) is refused,
// so a compromised renderer cannot use it to launch arbitrary handlers.
func (a *App) OpenFolder(path string) error {
	target, err := a.openableFolder(path)
	if err != nil {
		return err
	}
	opener, err := firstRegularFile(folderOpenerCandidates(goruntime.GOOS, os.Getenv("SystemRoot")))
	if err != nil {
		return err
	}
	return startProcess(opener, target)
}

// startProcess launches the file manager without waiting for it; replaced in tests.
var startProcess = func(name string, arg string) error { return exec.Command(name, arg).Start() }

// folderOpenerCandidates lists, for an OS, the absolute paths where its file-manager launcher may
// live. They are fixed system locations, never looked up through PATH, so a writable directory
// early in PATH cannot substitute its own "xdg-open" or "open" (Sonar go:S4036).
func folderOpenerCandidates(goos, systemRoot string) []string {
	switch goos {
	case "windows":
		if !isWindowsAbs(systemRoot) {
			systemRoot = `C:\Windows`
		}
		return []string{strings.TrimRight(systemRoot, `\`) + `\explorer.exe`}
	case "darwin":
		return []string{"/usr/bin/open"}
	default:
		return []string{"/usr/bin/xdg-open", "/bin/xdg-open", "/usr/local/bin/xdg-open", "/run/current-system/sw/bin/xdg-open"}
	}
}

// isWindowsAbs reports whether p is a drive-letter absolute path such as C:\Windows.
func isWindowsAbs(p string) bool {
	return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z'))
}

// firstRegularFile returns the first candidate that exists and is a regular file.
func firstRegularFile(candidates []string) (string, error) {
	for _, c := range candidates {
		if fi, err := os.Stat(c); err == nil && fi.Mode().IsRegular() {
			return c, nil
		}
	}
	return "", fmt.Errorf("no file manager launcher found in %v", candidates)
}

// openableFolder validates path and returns the absolute, symlink-resolved directory to open.
func (a *App) openableFolder(path string) (string, error) {
	if path == "" || !filepath.IsAbs(path) {
		return "", fmt.Errorf("refusing to open %q: not an absolute local path", path)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("refusing to open %q: %w", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	dir := resolved
	if !info.IsDir() {
		dir = filepath.Dir(resolved)
	}

	a.mu.Lock()
	roots := []string{a.downloadDir}
	for _, p := range a.sendable {
		roots = append(roots, filepath.Dir(p))
	}
	a.mu.Unlock()
	for _, root := range roots {
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if rel, err := filepath.Rel(r, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return dir, nil
		}
	}
	return "", fmt.Errorf("refusing to open %q: outside the download folder and the selected files", path)
}

// CopyToClipboard copies text to the native clipboard.
func (a *App) CopyToClipboard(text string) error {
	return wailsruntime.ClipboardSetText(a.ctx, text)
}

// GetClipboardText retrieves text from the native clipboard.
func (a *App) GetClipboardText() (string, error) {
	return wailsruntime.ClipboardGetText(a.ctx)
}

// QuitApplication terminates the desktop application cleanly.
func (a *App) QuitApplication() {
	if a.ctx != nil {
		wailsruntime.Quit(a.ctx)
	}
}

// OpenGitHub opens the project GitHub repository in the default web browser.
func (a *App) OpenGitHub() {
	if a.ctx != nil {
		wailsruntime.BrowserOpenURL(a.ctx, "https://github.com/bernardo125/File-Transfer-Utility")
	}
}
