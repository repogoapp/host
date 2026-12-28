package wsserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/randhex"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/screens"
)

// openAudio is the method a POST /audio body names; no Router method, as
// openEvents isn't.
const openAudio = "audio.open"

// AudioHeader names the open /audio a Watch's mic is for.
const AudioHeader = "RepoGo-Audio"

// AudioParams is audio.open's: what the stream carries, at least one. A mic
// left out leaves the Mac's own alone.
type AudioParams struct {
	Sound bool `json:"sound,omitempty"`
	Mic   bool `json:"mic,omitempty"`
}

// AudioOpened is audio.open's result. The key, there when the mic was asked
// for, stands in for a signature on the mic's upload, whose body has no end to
// sign: random, sent only inside the pinned TLS, and good for nothing but
// sound into this one stream.
type AudioOpened struct {
	Key string `json:"key,omitempty"`
}

const (
	// micPiece is the most of the mic passed on at once: 100 ms.
	micPiece = 4800
	// micSilence is how long an upload may send nothing. A muted Watch sends zeros.
	micSilence = 20 * time.Second
)

// audio is an Apple Watch's sound to and from this Mac: the audio-only /stream
// as two plain HTTPS requests, since its system blocks sockets. The Mac's sound
// goes out as the lines of POST /audio, and the mic comes in as the body of PUT
// /audio.
type audio struct {
	caller rpc.Caller
	// key lets the mic's upload in; empty without a mic.
	key string
	ctx context.Context
	lines

	inputMu sync.Mutex
	input   chan []byte
	over    bool
	// mic is the upload being heard, the newest.
	mic *upload
}

// upload is one PUT /audio.
type upload struct{ control *http.ResponseController }

func (a *audio) who() rpc.Caller                      { return a.caller }
func (a *audio) passthrough() bool                    { return true }
func (a *audio) drop()                                { a.stop() }
func (a *audio) Send(device.ID, string, []byte) error { return emit.ErrNoRoute }

// hear passes one input to the stream. Sound the stream is too far behind to
// take is dropped.
func (a *audio) hear(in screens.StreamInput) {
	b, err := json.Marshal(in)
	if err != nil {
		return
	}
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	a.queue(b)
}

// queue is hear's, under inputMu.
func (a *audio) queue(b []byte) {
	if a.over {
		return
	}
	select {
	case a.input <- b:
	default:
	}
}

// takeMic makes u the upload heard and cuts the one before it off mid-read.
func (a *audio) takeMic(u *upload) {
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	a.cutMic()
	a.mic = u
}

// cutMic ends the upload's read at once. Needs inputMu.
func (a *audio) cutMic() {
	if a.mic != nil {
		a.mic.control.SetReadDeadline(time.Now())
	}
}

// releaseMic is u's end: its connection may carry another request after it.
func (a *audio) releaseMic(u *upload) {
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	if a.mic == u {
		a.mic = nil
	}
}

// awaitMic lets u read once more, unless it was cut off.
func (a *audio) awaitMic(u *upload) bool {
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	if a.over || a.mic != u || a.ctx.Err() != nil {
		return false
	}
	u.control.SetReadDeadline(time.Now().Add(micSilence))
	return true
}

// hearMic passes on what u read, unless it was cut off meanwhile.
func (a *audio) hearMic(u *upload, pcm []byte) {
	b, err := json.Marshal(screens.StreamInput{Type: "mic_audio", MicAudio: &screens.MicAudioInput{PCM: pcm}})
	if err != nil {
		return
	}
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	if a.mic == u && a.ctx.Err() == nil {
		a.queue(b)
	}
}

func (a *audio) endInput() {
	a.inputMu.Lock()
	defer a.inputMu.Unlock()
	a.over = true
	close(a.input)
	a.cutMic()
}

// handleRemoteAudio is POST /audio over passthrough TLS, signed as a call is.
// Its first line answers, with the mic's key if it asked for one; then each
// line is what /stream would send: audio.message a text message, audio.frame a
// binary one. What it asked for is on from the start, until either side goes.
func (s *Server) handleRemoteAudio(w http.ResponseWriter, r *http.Request, unproven *atomic.Int32, stopping context.Context) {
	id, msg := s.readCall(w, r, unproven)
	if msg == nil {
		return
	}
	if msg.Method != openAudio {
		s.answer(w, jsonrpc.Fail(msg.ID, jsonrpc.CodeMethodNotFound, "this path only opens audio"))
		return
	}
	var params AudioParams
	if json.Unmarshal(msg.Params, &params) != nil || !params.Sound && !params.Mic {
		s.answer(w, jsonrpc.Fail(msg.ID, jsonrpc.CodeInvalidParams, "ask for the sound, the mic or both"))
		return
	}
	request, err := json.Marshal(screens.StreamRequest{
		Versions: []int{screens.StreamVersion}, Codecs: []screens.Codec{}, Screen: screens.DisplayID, AudioOnly: true})
	if err != nil {
		http.Error(w, "no reply", http.StatusInternalServerError)
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	defer context.AfterFunc(stopping, stop)()

	a := &audio{caller: rpc.Caller{Device: id, Scope: rpc.ScopeRemote}, ctx: ctx,
		lines: linesOn(w, stop), input: make(chan []byte, streamInput)}
	if params.Sound {
		a.hear(screens.StreamInput{Type: "sound", Sound: &screens.SoundInput{On: true}})
	}
	if params.Mic {
		a.key = randhex.New(32)
		a.hear(screens.StreamInput{Type: "mic", Mic: &screens.MicInput{On: true}})
	}
	defer context.AfterFunc(ctx, func() {
		a.inputMu.Lock()
		defer a.inputMu.Unlock()
		a.cutMic()
	})()
	defer a.endInput()
	defer a.close()

	held := s.holdStream(a)
	defer s.releaseStream(a)
	if !held {
		return
	}
	s.takeAudio(a)
	defer s.releaseAudio(a)
	result, err := json.Marshal(AudioOpened{Key: a.key})
	if err != nil {
		return
	}
	opened, err := jsonrpc.Encode(&jsonrpc.Message{JSONRPC: jsonrpc.Version, ID: msg.ID, Result: result})
	if err != nil {
		return
	}
	a.mu.Lock()
	err = a.write(opened)
	a.mu.Unlock()
	if err != nil {
		return
	}
	go a.keepAlive(ctx)

	s.log.Info("wsserver: audio opened", "device", id, "sound", params.Sound, "mic", params.Mic)
	reply := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		return a.push("audio.message", b)
	}
	err = s.cfg.Stream(ctx, a.caller, request, func(frame []byte) error {
		b, err := json.Marshal(AudioFrame{Frame: frame})
		if err != nil {
			return err
		}
		return a.push("audio.frame", b)
	}, reply, a.input)
	s.log.Info("wsserver: audio closed", "device", id, "err", err)
	if err != nil && ctx.Err() == nil {
		reply(streamFailed(err))
	}
}

// AudioFrame is audio.frame's params: a binary message of /stream.
type AudioFrame struct {
	Frame []byte `json:"frame"`
}

// handleRemoteMic is PUT /audio: the Watch's mic as 16-bit mono PCM at 24 kHz,
// for as long as the call. Its answer comes only at the end.
func (s *Server) handleRemoteMic(w http.ResponseWriter, r *http.Request) {
	a := s.audioFor(r.Header.Get(AudioHeader))
	if a == nil {
		w.Header().Set("Connection", "close")
		http.Error(w, "no such call", http.StatusForbidden)
		return
	}
	u := &upload{control: http.NewResponseController(w)}
	a.takeMic(u)
	defer a.releaseMic(u)

	piece := make([]byte, micPiece)
	have := 0
	for a.awaitMic(u) {
		n, err := r.Body.Read(piece[have:])
		have += n
		// Whole samples only: a read may end inside one.
		if whole := have &^ 1; whole > 0 {
			a.hearMic(u, piece[:whole])
			have = copy(piece, piece[whole:have])
		}
		if err != nil {
			if err != io.EOF {
				s.log.Debug("wsserver: the Watch's mic stopped", "device", a.caller.Device, "err", err)
			}
			return
		}
	}
}

// takeAudio makes a the device's one stream here, ending an earlier one, whose
// Watch lost it and came back.
func (s *Server) takeAudio(a *audio) {
	s.mu.Lock()
	old := s.audio[a.caller.Device]
	s.audio[a.caller.Device] = a
	s.mu.Unlock()
	if old != nil {
		old.drop()
	}
}

func (s *Server) releaseAudio(a *audio) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.audio[a.caller.Device] == a {
		delete(s.audio, a.caller.Device)
	}
}

// audioFor is the open stream whose mic the key is for.
func (s *Server) audioFor(key string) *audio {
	if key == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.audio {
		if a.key != "" && subtle.ConstantTimeCompare([]byte(a.key), []byte(key)) == 1 && a.ctx.Err() == nil {
			return a
		}
	}
	return nil
}
