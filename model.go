package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	errAudioTooLong  = errors.New("decoded audio is too long")
	errAudioTooShort = errors.New("decoded audio is too short")
)

type modelPool struct {
	mu      sync.Mutex
	slots   []modelSlot
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

// Each slot keeps at most one live Python process and one outstanding request.
// The request may still own the slot if its worker exits and is replaced.
type modelSlot struct {
	process *modelProcess
	busy    bool
}

func startPool(ctx context.Context, cfg config) *modelPool {
	ctx, cancel := context.WithCancel(ctx)
	pool := &modelPool{slots: make([]modelSlot, cfg.concurrency), cancel: cancel}
	for i := range pool.slots {
		pool.workers.Go(func() { pool.supervise(ctx, i, cfg) })
	}
	return pool
}

func (p *modelPool) close() {
	p.cancel()
	p.workers.Wait()
}

func (p *modelPool) ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, slot := range p.slots {
		if slot.process.alive() {
			return true
		}
	}
	return false
}

func (p *modelPool) reserve() *reservation {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.slots {
		slot := &p.slots[i]
		if slot.busy || !slot.process.alive() {
			continue
		}
		slot.busy = true
		return &reservation{predict: slot.process.predict, release: func() {
			p.mu.Lock()
			slot.busy = false
			p.mu.Unlock()
		}}
	}
	return nil
}

func (p *modelPool) supervise(ctx context.Context, index int, cfg config) {
	for ctx.Err() == nil {
		proc, err := launchModel(cfg)
		if err == nil {
			startup, cancel := context.WithTimeout(ctx, cfg.startupTimeout)
			var hello workerResponse
			hello, err = proc.exchange(startup, "")
			cancel()
			if err == nil && !hello.Ready {
				err = errors.New("invalid model readiness response")
			}
			if err == nil {
				p.mu.Lock()
				p.slots[index].process = proc
				p.mu.Unlock()
				log.Printf("model worker %d ready", index+1)

				select {
				case <-ctx.Done():
				case <-proc.exited:
				}
				p.mu.Lock()
				p.slots[index].process = nil
				p.mu.Unlock()
				err = errors.New("model process exited")
			}
			proc.kill()
			<-proc.exited
		}
		if ctx.Err() != nil {
			return
		}
		log.Printf("model worker %d unavailable, retrying in 3s: %v", index+1, err)
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type modelProcess struct {
	cmd     *exec.Cmd
	input   *os.File
	output  *bufio.Reader
	exited  chan struct{}
	retired atomic.Bool
}

type workerResponse struct {
	Ready  bool    `json:"ready"`
	Genres []genre `json:"genres"`
	Error  string  `json:"error"`
}

func launchModel(cfg config) (*modelProcess, error) {
	readInput, writeInput, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer readInput.Close()
	readOutput, writeOutput, err := os.Pipe()
	if err != nil {
		writeInput.Close()
		return nil, err
	}
	defer writeOutput.Close()

	cmd := exec.Command(cfg.python, cfg.workerScript, cfg.modelDir, strconv.Itoa(cfg.maxAudioSec))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = readInput, writeOutput, os.Stderr
	if err := cmd.Start(); err != nil {
		writeInput.Close()
		readOutput.Close()
		return nil, err
	}
	proc := &modelProcess{
		cmd:    cmd,
		input:  writeInput,
		output: bufio.NewReaderSize(readOutput, 128<<10),
		exited: make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(proc.exited)
		writeInput.Close()
		readOutput.Close()
	}()
	return proc, nil
}

func (p *modelProcess) alive() bool {
	if p == nil || p.retired.Load() {
		return false
	}
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *modelProcess) kill() {
	if !p.retired.Swap(true) {
		_ = p.cmd.Process.Kill()
	}
}

// An empty path reads the startup handshake. All subsequent exchanges send
// one WAV path and read one reply. A canceled exchange retires the process so
// inference cannot continue past the deadline or leave a stale reply in the pipe.
func (p *modelProcess) exchange(ctx context.Context, path string) (workerResponse, error) {
	if err := ctx.Err(); err != nil {
		return workerResponse{}, err
	}
	type result struct {
		reply workerResponse
		err   error
	}
	done := make(chan result, 1)
	go func() {
		reply, err := p.call(path)
		done <- result{reply, err}
	}()
	select {
	case <-ctx.Done():
		p.kill()
		<-done
		return workerResponse{}, ctx.Err()
	case result := <-done:
		if result.err != nil {
			p.kill()
		}
		return result.reply, result.err
	}
}

func (p *modelProcess) call(path string) (workerResponse, error) {
	if path != "" {
		if err := json.NewEncoder(p.input).Encode(map[string]string{"path": path}); err != nil {
			return workerResponse{}, err
		}
	}
	line, err := p.output.ReadSlice('\n')
	if err != nil {
		return workerResponse{}, err
	}
	var reply workerResponse
	if err := json.Unmarshal(line, &reply); err != nil {
		return workerResponse{}, errors.New("invalid model worker response")
	}
	return reply, nil
}

func (p *modelProcess) predict(ctx context.Context, path string) ([]genre, error) {
	reply, err := p.exchange(ctx, path)
	if err != nil {
		return nil, err
	}
	switch reply.Error {
	case "audio_too_long":
		return nil, errAudioTooLong
	case "audio_too_short":
		return nil, errAudioTooShort
	case "":
		if len(reply.Genres) == 400 && !reply.Ready {
			return reply.Genres, nil
		}
	}
	p.kill()
	return nil, errors.New("unexpected inference response")
}
