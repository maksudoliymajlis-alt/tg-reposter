package reader

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/session"
	gotg "github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"tg-reposter/internal/config"
	"tg-reposter/internal/telegram"
)

// BotAccessChecker abstracts Bot API membership checks so the reader avoids duplicating Bot API updates.
type BotAccessChecker interface {
	GetChatMember(ctx context.Context, chatID any, userID int64) (*telegram.ChatMember, error)
}

// AuthStep identifies whether interactive MTProto login is currently waiting for user input.
type AuthStep string

const (
	AuthIdle         AuthStep = ""
	AuthConnecting   AuthStep = "connecting"
	AuthAwaitingCode AuthStep = "awaiting_code"
	AuthAwaiting2FA  AuthStep = "awaiting_2fa"
)

// Status describes the current runtime state of the MTProto userbot reader.
type Status struct {
	Configured     bool
	Authorized     bool
	Connected      bool
	Watching       bool
	WatchingReason string
	AuthStep       AuthStep
	UserID         int64
	Username       string
	Phone          string
	SessionExists  bool
	LastError      string
	LastForwardAt  time.Time
}

type forwardJob struct {
	botChatID  int64
	msgIDs     []int
	noforwards bool
}

type albumPending struct {
	botChatID  int64
	msgIDs     []int
	noforwards bool
	firstAt    time.Time
	timer      *time.Timer
}

// Manager runs an optional MTProto userbot reader to mirror source channels where the bot lacks admin rights.
type Manager struct {
	store       *config.Store
	botChecker  BotAccessChecker
	botID       int64
	botUsername string
	sessionPath string
	notifyAdmin func(string)

	triggerCh  chan struct{}
	syncWakeCh chan struct{}
	cleanDMCh  chan struct{}

	alertMu sync.Mutex
	alertAt map[string]time.Time

	ctrlMu          sync.Mutex
	runCancel       context.CancelFunc
	wantInteractive bool
	codeCh          chan string
	passCh          chan string

	stateMu        sync.RWMutex
	connected      bool
	authorized     bool
	watching       bool
	watchingReason string
	authStep       AuthStep
	lastError      string
	lastForwardAt  time.Time

	targetMu      sync.RWMutex
	mtprotoToBot  map[int64]int64
	watchedBotIDs map[int64]bool

	forwardedMu  sync.RWMutex
	forwardedDM  map[int64]int64
	forwardedOrd []int64

	adminCacheMu sync.Mutex
	adminCache   map[int64]adminCacheEntry

	peerMu          sync.Mutex
	botPeer         tg.InputPeerClass
	botUser         tg.InputUserClass
	botStarted      bool
	channelPeers    map[int64]resolvedChannel
	joinedOnce      map[int64]bool
	initializedCh   map[int64]bool
	restrictedChErr map[int64]bool

	msgMu     sync.Mutex
	seenIDs   map[int64]map[int]struct{}
	albums    map[string]*albumPending
	forwardCh chan forwardJob
}

type adminCacheEntry struct {
	isAdmin   bool
	checkedAt time.Time
}

type resolvedChannel struct {
	mtprotoID int64
	peer      tg.InputPeerClass
	input     tg.InputChannelClass
	left      bool
}

// NewManager creates a userbot reader manager. notifyAdmin may be nil if alerts are handled elsewhere.
func NewManager(
	store *config.Store,
	botChecker BotAccessChecker,
	botID int64,
	botUsername string,
	sessionPath string,
	notifyAdmin func(string),
) *Manager {
	if notifyAdmin == nil {
		notifyAdmin = func(string) {}
	}
	return &Manager{
		store:           store,
		botChecker:      botChecker,
		botID:           botID,
		botUsername:     strings.TrimPrefix(botUsername, "@"),
		sessionPath:     sessionPath,
		notifyAdmin:     notifyAdmin,
		triggerCh:       make(chan struct{}, 1),
		syncWakeCh:      make(chan struct{}, 1),
		cleanDMCh:       make(chan struct{}, 1),
		alertAt:         make(map[string]time.Time),
		mtprotoToBot:    make(map[int64]int64),
		watchedBotIDs:   make(map[int64]bool),
		forwardedDM:     make(map[int64]int64),
		adminCache:      make(map[int64]adminCacheEntry),
		channelPeers:    make(map[int64]resolvedChannel),
		joinedOnce:      make(map[int64]bool),
		initializedCh:   make(map[int64]bool),
		restrictedChErr: make(map[int64]bool),
		seenIDs:         make(map[int64]map[int]struct{}),
		albums:          make(map[string]*albumPending),
		forwardCh:       make(chan forwardJob, 128),
	}
}

// Run supervises the MTProto client lifecycle until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	backoff := 3 * time.Second
	for ctx.Err() == nil {
		cfg := m.store.Snapshot()

		m.ctrlMu.Lock()
		interactive := m.wantInteractive
		m.ctrlMu.Unlock()

		hasSession := fileExists(m.sessionPath)
		shouldConnect := cfg.Userbot.IsConfigured() && cfg.Userbot.Mode != config.UserbotModeOff && (interactive || hasSession)

		if !shouldConnect {
			m.setConnectionState(false, cfg.Userbot.UserID != 0 && hasSession, AuthIdle)
			m.updateWatchState(false, idleReason(cfg, hasSession))
			select {
			case <-ctx.Done():
				return
			case <-m.triggerCh:
				backoff = 3 * time.Second
				continue
			}
		}

		cycleCtx, cancel := context.WithCancel(ctx)
		m.ctrlMu.Lock()
		m.runCancel = cancel
		if interactive {
			m.wantInteractive = false
		}
		m.ctrlMu.Unlock()

		stopWait, err := m.runSession(cycleCtx, cfg, interactive)
		cancel()

		m.ctrlMu.Lock()
		m.runCancel = nil
		m.ctrlMu.Unlock()
		m.setConnectionState(false, false, AuthIdle)
		m.clearTargets()

		if ctx.Err() != nil {
			return
		}

		// Interrupted cleanly due to NotifyChanged / StartAuth: restart immediately.
		if errors.Is(err, context.Canceled) {
			select {
			case <-m.triggerCh:
			default:
			}
			backoff = 3 * time.Second
			continue
		}

		if err != nil {
			m.setLastError(err.Error())
			log.Printf("userbot session ended: %v", err)
		}

		// Never auto-retry if session requires interactive user login or hit a permanent stop condition.
		if stopWait {
			m.updateWatchState(false, "ожидает входа или настройки")
			select {
			case <-ctx.Done():
				return
			case <-m.triggerCh:
				backoff = 3 * time.Second
			}
			continue
		}

		select {
		case <-ctx.Done():
			return
		case <-m.triggerCh:
			backoff = 3 * time.Second
		case <-time.After(backoff):
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}

// StartAuth cancels any active run and initiates an interactive MTProto authorization flow.
func (m *Manager) StartAuth() error {
	cfg := m.store.Snapshot()
	if !cfg.Userbot.IsConfigured() {
		return errors.New("сначала укажите API ID, API Hash и номер телефона")
	}
	if cfg.Userbot.Mode == config.UserbotModeOff {
		_ = m.store.Update(func(c *config.Config) {
			c.Userbot.Mode = config.UserbotModeAuto
		})
	}

	m.ctrlMu.Lock()
	m.wantInteractive = true
	m.codeCh = make(chan string, 1)
	m.passCh = make(chan string, 1)
	cancel := m.runCancel
	m.ctrlMu.Unlock()

	m.setLastError("")
	m.setAuthStep(AuthConnecting)
	if cancel != nil {
		cancel()
	}
	m.signalTrigger()
	return nil
}

// CancelAuth aborts an in-progress interactive code/password prompt.
func (m *Manager) CancelAuth() {
	m.ctrlMu.Lock()
	m.wantInteractive = false
	cancel := m.runCancel
	m.ctrlMu.Unlock()
	m.setAuthStep(AuthIdle)
	if cancel != nil {
		cancel()
	}
}

// Logout stops the MTProto session, deletes the saved session file, and clears stored user identity.
func (m *Manager) Logout() error {
	m.ctrlMu.Lock()
	m.wantInteractive = false
	cancel := m.runCancel
	m.ctrlMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if err := os.Remove(m.sessionPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_ = m.store.Update(func(c *config.Config) {
		c.Userbot.UserID = 0
		c.Userbot.Username = ""
	})
	m.setConnectionState(false, false, AuthIdle)
	m.setLastError("")
	m.updateWatchState(false, "сессия сброшена")
	m.signalTrigger()
	return nil
}

// SubmitCode delivers a Telegram login code entered by the admin (digits only).
func (m *Manager) SubmitCode(raw string) error {
	code := digitsOnly(raw)
	if len(code) < 4 {
		return errors.New("код должен содержать минимум 4 цифры (можно с пробелами или дефисами, например 1-2-3-4-5)")
	}
	m.ctrlMu.Lock()
	ch := m.codeCh
	m.ctrlMu.Unlock()
	if ch == nil {
		return errors.New("сейчас код подтверждения не ожидается")
	}
	select {
	case ch <- code:
		return nil
	default:
		return errors.New("код уже передан на проверку")
	}
}

// SubmitPassword delivers the Telegram 2FA cloud password entered by the admin.
func (m *Manager) SubmitPassword(pw string) error {
	pw = strings.TrimSpace(pw)
	if pw == "" {
		return errors.New("пароль 2FA не может быть пустым")
	}
	m.ctrlMu.Lock()
	ch := m.passCh
	m.ctrlMu.Unlock()
	if ch == nil {
		return errors.New("сейчас пароль 2FA не ожидается")
	}
	select {
	case ch <- pw:
		return nil
	default:
		return errors.New("пароль уже передан на проверку")
	}
}

// CleanDMNow requests an immediate cleanup sweep of old forwarded messages in the bot DM.
func (m *Manager) CleanDMNow() {
	select {
	case m.cleanDMCh <- struct{}{}:
	default:
	}
}

func (m *Manager) alertOnce(key string, cooldown time.Duration, msg string) {
	if msg == "" {
		return
	}
	now := time.Now()
	m.alertMu.Lock()
	if prev, ok := m.alertAt[key]; ok && now.Sub(prev) < cooldown {
		m.alertMu.Unlock()
		return
	}
	m.alertAt[key] = now
	m.alertMu.Unlock()
	m.notifyAdmin(msg)
}

// NotifyChanged notifies the manager that config/source/mode has changed.
func (m *Manager) NotifyChanged(reconnect bool) {
	m.adminCacheMu.Lock()
	m.adminCache = make(map[int64]adminCacheEntry)
	m.adminCacheMu.Unlock()

	if reconnect {
		m.ctrlMu.Lock()
		cancel := m.runCancel
		m.ctrlMu.Unlock()
		if cancel != nil {
			cancel()
		}
		m.signalTrigger()
		return
	}

	select {
	case m.syncWakeCh <- struct{}{}:
	default:
	}
	m.signalTrigger()
}

// LookupDMChannel returns the logical Bot API source channel ID for a DM message forwarded by this reader.
func (m *Manager) LookupDMChannel(dmMsgID int64) (int64, bool) {
	m.forwardedMu.RLock()
	defer m.forwardedMu.RUnlock()
	srcID, ok := m.forwardedDM[dmMsgID]
	return srcID, ok
}

// IsWatchingChannel reports whether channelID is currently actively read via MTProto userbot.
func (m *Manager) IsWatchingChannel(channelID int64) bool {
	m.targetMu.RLock()
	defer m.targetMu.RUnlock()
	return m.watchedBotIDs[channelID]
}

// Status returns a thread-safe snapshot of the reader's state.
func (m *Manager) Status() Status {
	cfg := m.store.Snapshot()
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return Status{
		Configured:     cfg.Userbot.IsConfigured(),
		Authorized:     m.authorized,
		Connected:      m.connected,
		Watching:       m.watching,
		WatchingReason: m.watchingReason,
		AuthStep:       m.authStep,
		UserID:         cfg.Userbot.UserID,
		Username:       cfg.Userbot.Username,
		Phone:          cfg.Userbot.Phone,
		SessionExists:  fileExists(m.sessionPath),
		LastError:      m.lastError,
		LastForwardAt:  m.lastForwardAt,
	}
}

func (m *Manager) runSession(ctx context.Context, cfg config.Config, interactive bool) (stopWithoutRetry bool, err error) {
	if err := os.MkdirAll(filepath.Dir(m.sessionPath), 0o700); err != nil {
		return true, fmt.Errorf("create session dir: %w", err)
	}

	m.resetSessionState()

	dispatcher := tg.NewUpdateDispatcher()
	dispatcher.OnNewChannelMessage(m.onNewChannelMessage)

	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	client := gotg.NewClient(cfg.Userbot.AppID, cfg.Userbot.AppHash, gotg.Options{
		SessionStorage: &session.FileStorage{Path: m.sessionPath},
		UpdateHandler:  dispatcher,
		Resolver: dcs.Plain(dcs.PlainOptions{
			Network: "tcp4",
			Dial:    dialer.DialContext,
		}),
	})

	runErr := client.Run(ctx, func(runCtx context.Context) error {
		st, err := client.Auth().Status(runCtx)
		if err != nil {
			return fmt.Errorf("auth status: %w", err)
		}

		if !st.Authorized {
			if !interactive {
				stopWithoutRetry = true
				m.notifyAdmin("⚠️ Сессия юзербота не авторизована. Откройте /start → «📱 Юзербот-читатель» и выполните вход.")
				return errors.New("сессия не авторизована — нажмите «Войти / Получить код»")
			}
			flow := auth.NewFlow(&interactiveAuthenticator{
				mgr:   m,
				phone: cfg.Userbot.Phone,
			}, auth.SendCodeOptions{})
			if err := client.Auth().IfNecessary(runCtx, flow); err != nil {
				stopWithoutRetry = true
				m.notifyAdmin("❌ Ошибка входа юзербота: " + err.Error())
				return err
			}
		}

		self, err := client.Self(runCtx)
		if err != nil {
			return fmt.Errorf("fetch self: %w", err)
		}
		uname, _ := self.GetUsername()
		phone, _ := self.GetPhone()
		_ = m.store.Update(func(c *config.Config) {
			c.Userbot.UserID = self.ID
			c.Userbot.Username = uname
			if phone != "" && !strings.HasPrefix(phone, "+") {
				c.Userbot.Phone = "+" + phone
			} else if phone != "" {
				c.Userbot.Phone = phone
			}
		})

		m.setConnectionState(true, true, AuthIdle)
		m.setLastError("")
		if interactive {
			label := cfg.Userbot.Phone
			if uname != "" {
				label = "@" + uname + " (" + label + ")"
			}
			m.notifyAdmin(fmt.Sprintf("✅ Юзербот авторизован: <b>%s</b> (ID: <code>%d</code>).\nТеперь можно привязать любые публичные или подписанные каналы как материнские — даже без прав админа для бота.", label, self.ID))
		}

		return m.watchLoop(runCtx, client.API())
	})

	if rpcErr, ok := tgerr.As(runErr); ok {
		switch rpcErr.Type {
		case "API_ID_INVALID", "PHONE_NUMBER_INVALID", "PHONE_NUMBER_BANNED", "AUTH_KEY_UNREGISTERED", "SESSION_REVOKED":
			stopWithoutRetry = true
			m.alertOnce("fatal:"+rpcErr.Type, 6*time.Hour, fmt.Sprintf("⚠️ <b>Сессия юзербота остановлена</b>\nКод Telegram: <code>%s</code>\n\nОткройте /start → <b>📱 Юзербот</b> и выполните вход заново.", rpcErr.Type))
		}
	}
	return stopWithoutRetry, runErr
}

type interactiveAuthenticator struct {
	mgr   *Manager
	phone string
}

func (a *interactiveAuthenticator) Phone(_ context.Context) (string, error) {
	return a.phone, nil
}

func (a *interactiveAuthenticator) Code(ctx context.Context, sent *tg.AuthSentCode) (string, error) {
	a.mgr.setAuthStep(AuthAwaitingCode)
	delivery := "в приложение Telegram"
	if sent != nil {
		switch sent.Type.(type) {
		case *tg.AuthSentCodeTypeSMS, *tg.AuthSentCodeTypeFragmentSMS, *tg.AuthSentCodeTypeFirebaseSMS:
			delivery = "по SMS"
		case *tg.AuthSentCodeTypeCall, *tg.AuthSentCodeTypeFlashCall, *tg.AuthSentCodeTypeMissedCall:
			delivery = "звонком"
		}
	}
	a.mgr.notifyAdmin(fmt.Sprintf(
		"📨 <b>Код входа отправлен %s</b> на <code>%s</code>.\n\n⚠️ <b>ВАЖНО:</b> не пересылайте и не пишите код простыми цифрами подряд — Telegram сразу аннулирует такой код!\nОтправьте код сюда с дефисами или пробелами, например: <code>1-2-3-4-5</code>",
		delivery, a.phone,
	))

	a.mgr.ctrlMu.Lock()
	ch := a.mgr.codeCh
	a.mgr.ctrlMu.Unlock()
	if ch == nil {
		return "", errors.New("ввод кода отменён")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	select {
	case <-waitCtx.Done():
		return "", errors.New("истекло время ожидания кода (3 минуты)")
	case code := <-ch:
		return code, nil
	}
}

func (a *interactiveAuthenticator) Password(ctx context.Context) (string, error) {
	a.mgr.setAuthStep(AuthAwaiting2FA)
	a.mgr.notifyAdmin("🔐 На аккаунте включена облачная 2FA-защита.\n\nОтправьте <b>облачный пароль</b> следующим сообщением (после входа бот удалит сообщение с паролем из чата).")

	a.mgr.ctrlMu.Lock()
	ch := a.mgr.passCh
	a.mgr.ctrlMu.Unlock()
	if ch == nil {
		return "", errors.New("ввод пароля отменён")
	}

	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	select {
	case <-waitCtx.Done():
		return "", errors.New("истекло время ожидания пароля 2FA (3 минуты)")
	case pw := <-ch:
		return pw, nil
	}
}

func (a *interactiveAuthenticator) AcceptTermsOfService(_ context.Context, _ tg.HelpTermsOfService) error {
	return nil
}

func (a *interactiveAuthenticator) SignUp(_ context.Context) (auth.UserInfo, error) {
	return auth.UserInfo{}, errors.New("номер ещё не зарегистрирован в Telegram — сначала войдите с телефона в официальном приложении")
}

func (m *Manager) signalTrigger() {
	select {
	case m.triggerCh <- struct{}{}:
	default:
	}
}

func (m *Manager) setConnectionState(connected, authorized bool, step AuthStep) {
	m.stateMu.Lock()
	m.connected = connected
	m.authorized = authorized
	m.authStep = step
	m.stateMu.Unlock()
}

func (m *Manager) setAuthStep(step AuthStep) {
	m.stateMu.Lock()
	m.authStep = step
	m.stateMu.Unlock()
}

func (m *Manager) setLastError(msg string) {
	m.stateMu.Lock()
	m.lastError = msg
	m.stateMu.Unlock()
}

func (m *Manager) updateWatchState(watching bool, reason string) {
	m.stateMu.Lock()
	m.watching = watching
	m.watchingReason = reason
	m.stateMu.Unlock()
}

func idleReason(cfg config.Config, hasSession bool) string {
	switch {
	case cfg.Userbot.Mode == config.UserbotModeOff:
		return "отключён в настройках"
	case !cfg.Userbot.IsConfigured():
		return "нужны API ID и API Hash"
	case !hasSession:
		return "ожидает входа (нет сессии)"
	default:
		return "остановлен"
	}
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// digitsOnly extracts ASCII digits so spaced/hyphenated Telegram login codes parse cleanly.
func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
