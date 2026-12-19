package voice

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/jpaquay/shelfbox/internal/crypto"
	"github.com/jpaquay/shelfbox/internal/db"
)

const (
	DefaultModel    = "gemini-live-1"
	DefaultVoice    = "Puck"
	DefaultEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"
	InputSampleHz   = 16000
	OutputSampleHz  = 24000
)

var CuratedVoices = []string{
	"Puck",
	"Aoede",
	"Sulafat",
	"Kore",
	"Fenrir",
	"Charon",
	"Zephyr",
	"Leda",
}

// Config configures the Gemini Live voice navigation bridge.
type Config struct {
	Model                 string
	Voice                 string
	Endpoint              string
	AllowedOriginPatterns []string
	ResolveKey            func(ctx context.Context) (apiKey string, fromServer bool)
	AllowSession          func(ctx context.Context, fromServer bool) bool
	ReserveSession        func(ctx context.Context, r *http.Request) (apiKey, keySource string, commit func(), release func(), httpStatus int, errCode, errMsg string)
	OnUpstreamError       func(ctx context.Context, keySource string, err error)
}

// NormalizeVoice returns a curated Gemini Live prebuilt voice name, falling back to DefaultVoice.
func NormalizeVoice(raw string) string {
	trimmed := strings.TrimSpace(raw)
	for _, v := range CuratedVoices {
		if strings.EqualFold(v, trimmed) {
			return v
		}
	}
	return DefaultVoice
}

// Service exposes voice capability status and the bidirectional WebSocket bridge to Gemini Live.
type Service struct {
	cfg   Config
	store db.Store
}

// NewService constructs a Gemini Live voice Service backed by store.
func NewService(cfg Config, store db.Store) *Service {
	if strings.TrimSpace(cfg.Model) == "" {
		cfg.Model = DefaultModel
	}
	cfg.Voice = NormalizeVoice(cfg.Voice)
	if strings.TrimSpace(cfg.Endpoint) == "" {
		cfg.Endpoint = DefaultEndpoint
	}
	if len(cfg.AllowedOriginPatterns) > 0 {
		cleaned := make([]string, 0, len(cfg.AllowedOriginPatterns))
		for _, p := range cfg.AllowedOriginPatterns {
			if p = strings.TrimSpace(p); p != "" {
				cleaned = append(cleaned, p)
			}
		}
		cfg.AllowedOriginPatterns = cleaned
	}
	return &Service{cfg: cfg, store: store}
}

func (s *Service) resolveAPIKey(ctx context.Context) (string, bool) {
	if s.cfg.ResolveKey == nil {
		return "", false
	}
	return s.cfg.ResolveKey(ctx)
}

// HandleStatus returns non-secret voice capability metadata for the web UI.
func (s *Service) HandleStatus(w http.ResponseWriter, r *http.Request) {
	key, _ := s.resolveAPIKey(r.Context())
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled":           strings.TrimSpace(key) != "",
		"model":             s.cfg.Model,
		"default_voice":     s.cfg.Voice,
		"available_voices":  CuratedVoices,
		"input_sample_rate": InputSampleHz,
		"sample_rate":       OutputSampleHz,
	})
}

// SystemInstruction returns the ShelfBox librarian persona prompt for Gemini Live 1.
func SystemInstruction(route string) string {
	var b strings.Builder
	b.WriteString("You are ShelfBox Voice, a helpful, concise, and friendly personal library assistant for books, Franco-Belgian comics (BD), manga, and graphic novels. ")
	b.WriteString("Respond naturally in the same language the user speaks (English, French, or Dutch). Keep spoken replies concise (1-3 sentences unless listing books). ")
	b.WriteString("Whenever the user asks to navigate, search, filter, inspect a book, check series volume gaps, inspect shelves/locations, toggle dark/light theme, add a book, or update a reading status, ")
	b.WriteString("call the appropriate ShelfBox tool immediately so the web UI updates in real time alongside your spoken answer. ")
	b.WriteString("Never invent book titles, counts, or shelves — always query the tools first.")
	if strings.TrimSpace(route) != "" {
		fmt.Fprintf(&b, " The user is currently viewing the '%s' page.", strings.TrimSpace(route))
	}
	return b.String()
}

type clientCmd struct {
	Type  string `json:"type"`
	Voice string `json:"voice"`
	Route string `json:"route"`
	Text  string `json:"text"`
}

type outFrame struct {
	msgType websocket.MessageType
	data    []byte
}

// HandleWS upgrades a client WebSocket and bridges audio, text, and tool calls with Gemini Live.
func (s *Service) HandleWS(w http.ResponseWriter, r *http.Request) {
	var (
		apiKey    string
		keySource string
		commitFn  func()
		releaseFn func()
	)
	if s.cfg.ReserveSession != nil {
		var status int
		var errCode, errMsg string
		apiKey, keySource, commitFn, releaseFn, status, errCode, errMsg = s.cfg.ReserveSession(r.Context(), r)
		if status != 0 {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": crypto.RedactSecrets(errMsg),
				"code":  errCode,
			})
			return
		}
		if releaseFn != nil {
			defer func() {
				if releaseFn != nil {
					releaseFn()
				}
			}()
		}
	} else {
		var fromServer bool
		apiKey, fromServer = s.resolveAPIKey(r.Context())
		if strings.TrimSpace(apiKey) == "" {
			writeJSONError(w, http.StatusPreconditionRequired, "GEMINI_API_KEY is not configured")
			return
		}
		if s.cfg.AllowSession != nil && !s.cfg.AllowSession(r.Context(), fromServer) {
			writeJSONError(w, http.StatusTooManyRequests, "voice session quota reached; configure your own Gemini API key in Settings or try again later")
			return
		}
	}

	clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode: websocket.CompressionDisabled,
		OriginPatterns:  s.cfg.AllowedOriginPatterns,
	})
	if err != nil {
		return
	}
	clientConn.SetReadLimit(2 << 20)
	defer clientConn.Close(websocket.StatusNormalClosure, "")

	outCh := make(chan outFrame, 256)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for f := range outCh {
			wCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := clientConn.Write(wCtx, f.msgType, f.data)
			cancel()
			if err != nil {
				_ = clientConn.Close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}()

	bridge := newLiveBridge(r.Context(), s.cfg, s.store, apiKey, keySource, outCh)
	defer func() {
		bridge.Close()
		close(outCh)
		<-writerDone
	}()

	bridge.sendStatus("idle", "")
	committed := false

	for {
		msgType, raw, err := clientConn.Read(r.Context())
		if err != nil {
			return
		}

		if msgType == websocket.MessageBinary {
			if len(raw) > 0 {
				_ = bridge.SendAudio(r.Context(), raw)
			}
			continue
		}

		var cmd clientCmd
		if err := json.Unmarshal(raw, &cmd); err != nil {
			continue
		}

		switch strings.ToUpper(strings.TrimSpace(cmd.Type)) {
		case "PING":
			bridge.sendJSON(map[string]string{"type": "PONG"})
		case "START":
			// Re-check starter quota on subsequent START cycles over a single WebSocket so
			// STOP -> START looping cannot bypass StarterVoiceLimit when using the server key.
			if committed && keySource == "env" && s.cfg.ReserveSession != nil {
				newKey, newSrc, newCommit, newRelease, status, _, errMsg := s.cfg.ReserveSession(r.Context(), r)
				if status != 0 {
					bridge.sendError(crypto.RedactSecrets(errMsg))
					continue
				}
				apiKey, keySource, commitFn, releaseFn = newKey, newSrc, newCommit, newRelease
				committed = false
			}
			voice := s.cfg.Voice
			if strings.TrimSpace(cmd.Voice) != "" {
				voice = NormalizeVoice(cmd.Voice)
			}
			if err := bridge.Start(r.Context(), voice, cmd.Route); err != nil {
				if s.cfg.OnUpstreamError != nil {
					s.cfg.OnUpstreamError(r.Context(), keySource, err)
				}
				bridge.sendError(crypto.RedactSecrets(err.Error()))
			} else if !committed && commitFn != nil {
				committed = true
				commitFn()
				releaseFn = nil
			}
		case "STOP":
			bridge.Stop()
		case "AUDIO_END":
			_ = bridge.SendAudioEnd(r.Context())
		case "TEXT":
			if strings.TrimSpace(cmd.Text) != "" {
				if err := bridge.SendText(r.Context(), cmd.Text); err != nil {
					bridge.sendError(crypto.RedactSecrets(err.Error()))
				}
			}
		case "UI_CONTEXT":
			if strings.TrimSpace(cmd.Text) != "" {
				_ = bridge.SendContext(r.Context(), cmd.Text)
			}
		}
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

type liveBridge struct {
	userCtx   context.Context
	cfg       Config
	store     db.Store
	apiKey    string
	keySource string
	outCh     chan outFrame
	wg        sync.WaitGroup

	mu           sync.Mutex
	conn         *websocket.Conn
	epoch        uint64
	activeVoice  string
	resumeHandle string
	closed       bool
}

func newLiveBridge(userCtx context.Context, cfg Config, store db.Store, apiKey, keySource string, outCh chan outFrame) *liveBridge {
	return &liveBridge{
		userCtx:   userCtx,
		cfg:       cfg,
		store:     store,
		apiKey:    apiKey,
		keySource: keySource,
		outCh:     outCh,
	}
}

func (b *liveBridge) sendFrame(frame outFrame) {
	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return
	}
	select {
	case b.outCh <- frame:
	default:
	}
}

func (b *liveBridge) sendJSON(v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	b.sendFrame(outFrame{msgType: websocket.MessageText, data: data})
}

func (b *liveBridge) sendBinary(pcm []byte) {
	b.sendFrame(outFrame{msgType: websocket.MessageBinary, data: pcm})
}

func (b *liveBridge) sendStatus(state, detail string) {
	b.sendJSON(map[string]string{
		"type":   "STATUS",
		"state":  state,
		"detail": detail,
	})
}

func (b *liveBridge) sendError(msg string) {
	b.sendJSON(map[string]string{
		"type":  "ERROR",
		"error": msg,
	})
}

func (b *liveBridge) Start(ctx context.Context, voice, route string) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return fmt.Errorf("bridge closed")
	}
	if b.conn != nil && b.activeVoice == voice {
		b.mu.Unlock()
		b.sendStatus("ready", voice)
		return nil
	}
	oldConn := b.conn
	b.conn = nil
	b.epoch++
	if b.activeVoice != voice {
		b.resumeHandle = ""
	}
	resumeHandle := b.resumeHandle
	b.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.Close(websocket.StatusNormalClosure, "reconfigure")
	}

	b.sendStatus("connecting", "")
	newConn, err := b.dialAndSetup(ctx, voice, route, resumeHandle)
	if err != nil {
		b.sendStatus("idle", "")
		return err
	}

	b.mu.Lock()
	if b.closed || ctx.Err() != nil {
		b.mu.Unlock()
		_ = newConn.Close(websocket.StatusNormalClosure, "closed")
		return ctx.Err()
	}
	b.conn = newConn
	b.activeVoice = voice
	epoch := b.epoch
	b.wg.Add(1)
	b.mu.Unlock()

	go b.readUpstreamLoop(newConn, epoch)
	b.sendStatus("ready", voice)
	return nil
}

func (b *liveBridge) Stop() {
	b.mu.Lock()
	conn := b.conn
	b.conn = nil
	b.epoch++
	b.resumeHandle = ""
	b.mu.Unlock()
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "stopped")
	}
	b.sendStatus("idle", "")
}

func (b *liveBridge) Close() {
	b.mu.Lock()
	b.closed = true
	conn := b.conn
	b.conn = nil
	b.epoch++
	b.mu.Unlock()
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "closing")
	}
	b.wg.Wait()
}

func (b *liveBridge) writeUpstreamJSON(ctx context.Context, payload any) error {
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		return fmt.Errorf("voice session is not started")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	wCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return conn.Write(wCtx, websocket.MessageText, raw)
}

func (b *liveBridge) SendAudio(ctx context.Context, pcm []byte) error {
	return b.writeUpstreamJSON(ctx, map[string]any{
		"realtimeInput": map[string]any{
			"audio": map[string]any{
				"data":     base64.StdEncoding.EncodeToString(pcm),
				"mimeType": fmt.Sprintf("audio/pcm;rate=%d", InputSampleHz),
			},
		},
	})
}

func (b *liveBridge) SendAudioEnd(ctx context.Context) error {
	return b.writeUpstreamJSON(ctx, map[string]any{
		"realtimeInput": map[string]any{
			"audioStreamEnd": true,
		},
	})
}

func (b *liveBridge) SendText(ctx context.Context, text string) error {
	return b.writeUpstreamJSON(ctx, map[string]any{
		"realtimeInput": map[string]any{
			"text": text,
		},
	})
}

func (b *liveBridge) SendContext(ctx context.Context, text string) error {
	b.mu.Lock()
	hasConn := b.conn != nil
	b.mu.Unlock()
	if !hasConn {
		return nil
	}
	return b.writeUpstreamJSON(ctx, map[string]any{
		"clientContent": map[string]any{
			"turns": []map[string]any{
				{
					"role":  "user",
					"parts": []map[string]string{{"text": text}},
				},
			},
			"turnComplete": false,
		},
	})
}

func (b *liveBridge) dialAndSetup(ctx context.Context, voice, route, resumeHandle string) (*websocket.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	headers := http.Header{}
	headers.Set("x-goog-api-key", b.apiKey)

	conn, _, err := websocket.Dial(dialCtx, b.cfg.Endpoint, &websocket.DialOptions{
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return nil, fmt.Errorf("connect gemini live: %w", err)
	}
	conn.SetReadLimit(8 << 20)

	model := b.cfg.Model
	if !strings.HasPrefix(model, "models/") {
		model = "models/" + model
	}

	resumption := map[string]any{}
	if resumeHandle != "" {
		resumption["handle"] = resumeHandle
	}

	setupPayload := map[string]any{
		"setup": map[string]any{
			"model": model,
			"generationConfig": map[string]any{
				"responseModalities": []string{"AUDIO"},
				"speechConfig": map[string]any{
					"voiceConfig": map[string]any{
						"prebuiltVoiceConfig": map[string]any{
							"voiceName": voice,
						},
					},
				},
			},
			"systemInstruction": map[string]any{
				"parts": []map[string]string{
					{"text": SystemInstruction(route)},
				},
			},
			"tools": []map[string]any{
				{"functionDeclarations": ToolDeclarations()},
			},
			"inputAudioTranscription":  map[string]any{},
			"outputAudioTranscription": map[string]any{},
			"sessionResumption":        resumption,
			"contextWindowCompression": map[string]any{
				"slidingWindow": map[string]any{},
			},
		},
	}

	setupRaw, err := json.Marshal(setupPayload)
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "marshal setup")
		return nil, err
	}
	if err := conn.Write(dialCtx, websocket.MessageText, setupRaw); err != nil {
		_ = conn.Close(websocket.StatusGoingAway, "send setup")
		return nil, fmt.Errorf("send gemini live setup: %w", err)
	}

	for {
		_, msgRaw, err := conn.Read(dialCtx)
		if err != nil {
			_ = conn.Close(websocket.StatusGoingAway, "setup handshake failed")
			return nil, fmt.Errorf("gemini live setupComplete: %w", err)
		}
		var resp geminiServerMessage
		if err := json.Unmarshal(msgRaw, &resp); err != nil {
			continue
		}
		if resp.SetupComplete != nil {
			break
		}
	}

	return conn, nil
}

func (b *liveBridge) readUpstreamLoop(conn *websocket.Conn, epoch uint64) {
	defer b.wg.Done()
	ctx := context.Background()
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			b.mu.Lock()
			isCurrent := b.conn == conn && b.epoch == epoch
			if isCurrent {
				b.conn = nil
			}
			b.mu.Unlock()
			if isCurrent {
				b.sendStatus("idle", "")
			}
			return
		}

		b.mu.Lock()
		isCurrent := b.conn == conn && b.epoch == epoch
		b.mu.Unlock()
		if !isCurrent {
			return
		}

		var msg geminiServerMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}

		if msg.SessionResumptionUpdate != nil && msg.SessionResumptionUpdate.NewHandle != "" {
			b.mu.Lock()
			if b.epoch == epoch {
				b.resumeHandle = msg.SessionResumptionUpdate.NewHandle
			}
			b.mu.Unlock()
		}

		if msg.GoAway != nil {
			b.sendStatus("reconnecting", msg.GoAway.TimeLeft)
		}

		if msg.ToolCall != nil && len(msg.ToolCall.FunctionCalls) > 0 {
			var responses []map[string]any
			for _, fc := range msg.ToolCall.FunctionCalls {
				res, uiAction := ExecuteTool(b.userCtx, b.store, fc.Name, fc.Args)
				if uiAction != nil {
					b.sendJSON(map[string]any{
						"type":    "UI_ACTION",
						"action":  uiAction.Action,
						"payload": uiAction.Payload,
					})
				}
				responses = append(responses, map[string]any{
					"id":       fc.ID,
					"name":     fc.Name,
					"response": res,
				})
			}
			toolResp := map[string]any{
				"toolResponse": map[string]any{
					"functionResponses": responses,
				},
			}
			if rawResp, mErr := json.Marshal(toolResp); mErr == nil {
				wCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				_ = conn.Write(wCtx, websocket.MessageText, rawResp)
				cancel()
			}
		}

		if sc := msg.ServerContent; sc != nil {
			if sc.Interrupted {
				b.sendJSON(map[string]string{"type": "INTERRUPTED"})
			}
			if sc.ModelTurn != nil {
				for _, part := range sc.ModelTurn.Parts {
					if part.InlineData != nil && part.InlineData.Data != "" {
						pcm, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
						if err == nil && len(pcm) > 0 {
							b.sendBinary(pcm)
						}
					}
				}
			}
			if sc.InputTranscription != nil && sc.InputTranscription.Text != "" {
				b.sendJSON(map[string]string{
					"type": "INPUT_TRANSCRIPT",
					"text": sc.InputTranscription.Text,
				})
			}
			if sc.OutputTranscription != nil && sc.OutputTranscription.Text != "" {
				b.sendJSON(map[string]string{
					"type": "OUTPUT_TRANSCRIPT",
					"text": sc.OutputTranscription.Text,
				})
			}
			if sc.TurnComplete {
				b.sendJSON(map[string]string{"type": "TURN_COMPLETE"})
			}
		}
	}
}

type geminiServerMessage struct {
	SetupComplete *json.RawMessage `json:"setupComplete"`
	ServerContent *struct {
		ModelTurn *struct {
			Parts []struct {
				InlineData *struct {
					MimeType string `json:"mimeType"`
					Data     string `json:"data"`
				} `json:"inlineData"`
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"modelTurn"`
		InputTranscription *struct {
			Text string `json:"text"`
		} `json:"inputTranscription"`
		OutputTranscription *struct {
			Text string `json:"text"`
		} `json:"outputTranscription"`
		Interrupted  bool `json:"interrupted"`
		TurnComplete bool `json:"turnComplete"`
	} `json:"serverContent"`
	ToolCall *struct {
		FunctionCalls []struct {
			ID   string         `json:"id"`
			Name string         `json:"name"`
			Args map[string]any `json:"args"`
		} `json:"functionCalls"`
	} `json:"toolCall"`
	SessionResumptionUpdate *struct {
		NewHandle string `json:"newHandle"`
	} `json:"sessionResumptionUpdate"`
	GoAway *struct {
		TimeLeft string `json:"timeLeft"`
	} `json:"goAway"`
}
