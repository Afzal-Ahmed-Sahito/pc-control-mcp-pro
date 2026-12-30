//go:build windows

package platform

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// winrtOCRWorker maintains a warm hidden Windows PowerShell 5.1 host running the
// native Windows 10/11 WinRT Windows.Media.Ocr.OcrEngine. After one-time startup,
// each OCR call decodes in memory and returns full text + word-level bounding boxes
// in ~30-80ms with zero external installs (no Tesseract required).
type winrtOCRWorker struct {
	mu         sync.Mutex
	stopMu     sync.Mutex
	closed     bool
	stopCtx    context.Context
	stopCancel context.CancelFunc
	activeProc *os.Process
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdoutPipe io.ReadCloser
	stdout     *bufio.Reader
	lang       string
}

const winrtOCRScript = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Runtime.WindowsRuntime

$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
  $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and
  $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `'
})[0]

function Await-WinRT($op, $resultType) {
  $asTask = $asTaskGeneric.MakeGenericMethod($resultType)
  $task = $asTask.Invoke($null, @($op))
  $task.Wait()
  return $task.Result
}

[void][Windows.Media.Ocr.OcrEngine, Windows.Foundation, ContentType=WindowsRuntime]
[void][Windows.Graphics.Imaging.BitmapDecoder, Windows.Foundation, ContentType=WindowsRuntime]
[void][Windows.Graphics.Imaging.SoftwareBitmap, Windows.Foundation, ContentType=WindowsRuntime]
[void][Windows.Storage.Streams.InMemoryRandomAccessStream, Windows.Foundation, ContentType=WindowsRuntime]
[void][Windows.Storage.Streams.DataWriter, Windows.Foundation, ContentType=WindowsRuntime]

$engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromUserProfileLanguages()
if ($null -eq $engine) {
  $langs = [Windows.Media.Ocr.OcrEngine]::AvailableRecognizerLanguages
  if ($langs.Count -gt 0) {
    $engine = [Windows.Media.Ocr.OcrEngine]::TryCreateFromLanguage($langs[0])
  }
}
if ($null -eq $engine) {
  [Console]::Out.WriteLine("ERR:no Windows OCR language packs available")
  [Console]::Out.Flush()
  exit 1
}

function Escape-JsonStr([string]$s) {
  if ([string]::IsNullOrEmpty($s)) { return "" }
  $sb = New-Object System.Text.StringBuilder($s.Length + 8)
  for ($k = 0; $k -lt $s.Length; $k++) {
    $ch = $s[$k]
    $code = [int]$ch
    if ($code -lt 32) { [void]$sb.Append(' ') }
    elseif ($ch -eq '"') { [void]$sb.Append('\"') }
    elseif ($ch -eq '\') { [void]$sb.Append('\\') }
    else { [void]$sb.Append($ch) }
  }
  return $sb.ToString()
}

$langTag = [string]$engine.RecognizerLanguage.LanguageTag
[Console]::Out.WriteLine("READY|" + $langTag)
[Console]::Out.Flush()

while ($null -ne ($line = [Console]::In.ReadLine())) {
  $b64 = $line.Trim()
  if ([string]::IsNullOrEmpty($b64)) {
    [Console]::Out.WriteLine('{"text":"","words":[]}')
    [Console]::Out.Flush()
    continue
  }
  $ras = $null
  $writer = $null
  $bmp = $null
  try {
    $bytes = [Convert]::FromBase64String($b64)
    $ras = New-Object Windows.Storage.Streams.InMemoryRandomAccessStream
    $writer = New-Object Windows.Storage.Streams.DataWriter($ras.GetOutputStreamAt(0))
    $writer.WriteBytes($bytes)
    $storeTask = $writer.StoreAsync()
    $asStore = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
      $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and
      $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`1" + `'
    })[0].MakeGenericMethod([UInt32])
    $tStore = $asStore.Invoke($null, @($storeTask))
    $tStore.Wait()
    $ras.Seek(0)

    $decoder = Await-WinRT ([Windows.Graphics.Imaging.BitmapDecoder]::CreateAsync($ras)) ([Windows.Graphics.Imaging.BitmapDecoder])
    $bmp = Await-WinRT ($decoder.GetSoftwareBitmapAsync()) ([Windows.Graphics.Imaging.SoftwareBitmap])
    $ocr = Await-WinRT ($engine.RecognizeAsync($bmp)) ([Windows.Media.Ocr.OcrResult])

    $out = New-Object System.Text.StringBuilder(2048)
    $linesText = New-Object System.Text.StringBuilder(512)
    [void]$out.Append('{"words":[')
    $first = $true
    $lineIdx = 0
    foreach ($ln in $ocr.Lines) {
      if ($lineIdx -gt 0) { [void]$linesText.Append("` + "`n" + `") }
      [void]$linesText.Append($ln.Text)
      foreach ($w in $ln.Words) {
        $r = $w.BoundingRect
        if (-not $first) { [void]$out.Append(',') }
        $first = $false
        $x = [int][math]::Round($r.X)
        $y = [int][math]::Round($r.Y)
        $bw = [int][math]::Round($r.Width)
        $bh = [int][math]::Round($r.Height)
        [void]$out.Append('{"text":"').Append((Escape-JsonStr $w.Text))
        [void]$out.Append('","line":').Append($lineIdx)
        [void]$out.Append(',"x":').Append($x)
        [void]$out.Append(',"y":').Append($y)
        [void]$out.Append(',"width":').Append($bw)
        [void]$out.Append(',"height":').Append($bh).Append('}')
      }
      $lineIdx++
    }
    [void]$out.Append('],"text":"').Append((Escape-JsonStr $linesText.ToString())).Append('"}')
    [Console]::Out.WriteLine($out.ToString())
  } catch {
    $msg = Escape-JsonStr $_.Exception.Message
    [Console]::Out.WriteLine('{"error":"' + $msg + '"}')
  } finally {
    if ($null -ne $bmp) { try { $bmp.Dispose() } catch {} }
    if ($null -ne $writer) { try { $writer.Dispose() } catch {} }
    if ($null -ne $ras) { try { $ras.Dispose() } catch {} }
  }
  [Console]::Out.Flush()
}
`

func (w *winrtOCRWorker) isClosed() bool {
	w.stopMu.Lock()
	c := w.closed
	w.stopMu.Unlock()
	return c
}

func (w *winrtOCRWorker) close() {
	w.stopMu.Lock()
	w.closed = true
	cancel := w.stopCancel
	proc := w.activeProc
	w.stopMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if proc != nil {
		_ = proc.Kill()
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	w.resetLocked()
}

func (w *winrtOCRWorker) clearStopState(fallback context.CancelFunc) {
	w.stopMu.Lock()
	cancel := w.stopCancel
	w.stopCancel = nil
	w.stopCtx = nil
	w.activeProc = nil
	w.stopMu.Unlock()
	if cancel != nil {
		cancel()
	} else if fallback != nil {
		fallback()
	}
}

func (w *winrtOCRWorker) resetLocked() {
	w.clearStopState(nil)
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.stdoutPipe != nil {
		_ = w.stdoutPipe.Close()
		w.stdoutPipe = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
		_ = w.cmd.Wait()
	}
	w.cmd = nil
	w.stdout = nil
}

func (w *winrtOCRWorker) ensureStartedLocked(ctx context.Context) error {
	if w.isClosed() {
		return errors.New("WinRT OCR worker closed")
	}
	if w.cmd != nil && w.cmd.Process != nil && w.cmd.ProcessState == nil {
		return nil
	}
	w.resetLocked()

	stopCtx, stopCancel := context.WithCancel(context.Background())
	w.stopMu.Lock()
	if w.closed {
		w.stopMu.Unlock()
		stopCancel()
		return errors.New("WinRT OCR worker closed")
	}
	w.stopCtx = stopCtx
	w.stopCancel = stopCancel
	w.stopMu.Unlock()

	cmd := newHiddenPowerShellCommand(nil, winrtOCRScript)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		w.clearStopState(stopCancel)
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		w.clearStopState(stopCancel)
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutPipe.Close()
		w.clearStopState(stopCancel)
		return fmt.Errorf("start WinRT OCR worker: %w", err)
	}

	w.stopMu.Lock()
	w.activeProc = cmd.Process
	closedNow := w.closed
	w.stopMu.Unlock()
	if closedNow && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}

	reader := bufio.NewReaderSize(stdoutPipe, 512*1024)
	type bannerRes struct {
		lang string
		err  error
	}
	readyCh := make(chan bannerRes, 1)
	go func() {
		line, readErr := reader.ReadString('\n')
		if readErr != nil {
			readyCh <- bannerRes{err: readErr}
			return
		}
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "READY|") {
			readyCh <- bannerRes{lang: strings.TrimPrefix(trimmed, "READY|")}
			return
		}
		if strings.HasPrefix(trimmed, "ERR:") {
			readyCh <- bannerRes{err: errors.New(strings.TrimPrefix(trimmed, "ERR:"))}
			return
		}
		readyCh <- bannerRes{err: fmt.Errorf("unexpected WinRT OCR banner: %q", trimmed)}
	}()

	cleanupFailed := func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-readyCh
		_ = stdoutPipe.Close()
		_ = cmd.Wait()
		w.clearStopState(stopCancel)
	}

	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()

	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}

	select {
	case br := <-readyCh:
		if br.err != nil {
			_ = stdin.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = stdoutPipe.Close()
			_ = cmd.Wait()
			w.clearStopState(stopCancel)
			return br.err
		}
		w.lang = br.lang
	case <-stopCtx.Done():
		cleanupFailed()
		return errors.New("WinRT OCR worker closed during startup")
	case <-ctxDone:
		cleanupFailed()
		return ctx.Err()
	case <-timer.C:
		cleanupFailed()
		return errors.New("timed out starting WinRT OCR worker")
	}

	w.cmd = cmd
	w.stdin = stdin
	w.stdoutPipe = stdoutPipe
	w.stdout = reader
	return nil
}

type winrtOCRWireWord struct {
	Text   string `json:"text"`
	Line   int    `json:"line"`
	X      int    `json:"x"`
	Y      int    `json:"y"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

type winrtOCRWireResp struct {
	Text  string             `json:"text"`
	Words []winrtOCRWireWord `json:"words"`
	Error string             `json:"error"`
}

func (w *winrtOCRWorker) recognize(ctx context.Context, img []byte, originX, originY int, scaleX, scaleY float64) (*OCRResult, error) {
	if len(img) == 0 {
		return nil, errors.New("empty image for OCR")
	}
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStartedLocked(ctx); err != nil {
		return nil, err
	}

	encoded := base64.StdEncoding.EncodeToString(img)
	if _, err := fmt.Fprintln(w.stdin, encoded); err != nil {
		w.resetLocked()
		if err := w.ensureStartedLocked(ctx); err != nil {
			return nil, err
		}
		if _, err := fmt.Fprintln(w.stdin, encoded); err != nil {
			return nil, err
		}
	}

	stdout := w.stdout
	w.stopMu.Lock()
	var stopDone <-chan struct{}
	if w.stopCtx != nil {
		stopDone = w.stopCtx.Done()
	}
	w.stopMu.Unlock()

	type readRes struct {
		line string
		err  error
	}
	resCh := make(chan readRes, 1)
	go func() {
		line, err := stdout.ReadString('\n')
		resCh <- readRes{line: line, err: err}
	}()

	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()

	var raw string
	select {
	case r := <-resCh:
		if r.err != nil {
			w.resetLocked()
			return nil, fmt.Errorf("WinRT OCR worker read: %w", r.err)
		}
		raw = strings.TrimSpace(r.line)
	case <-stopDone:
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-resCh
		w.resetLocked()
		return nil, errors.New("WinRT OCR worker closed")
	case <-timeout.C:
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-resCh
		w.resetLocked()
		return nil, errors.New("WinRT OCR timed out")
	case <-ctx.Done():
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		<-resCh
		w.resetLocked()
		return nil, ctx.Err()
	}

	var parsed winrtOCRWireResp
	if err := json.Unmarshal([]byte(sanitizeJSONControlChars(raw)), &parsed); err != nil {
		return nil, fmt.Errorf("parse WinRT OCR output: %w", err)
	}
	if parsed.Error != "" {
		return nil, fmt.Errorf("WinRT OCR failed: %s", parsed.Error)
	}

	words := make([]OCRWord, 0, len(parsed.Words))
	for _, pw := range parsed.Words {
		if strings.TrimSpace(pw.Text) == "" {
			continue
		}
		px := originX + int(math.Round(float64(pw.X)*scaleX))
		py := originY + int(math.Round(float64(pw.Y)*scaleY))
		pwW := int(math.Round(float64(pw.Width) * scaleX))
		pwH := int(math.Round(float64(pw.Height) * scaleY))
		if pwW < 1 {
			pwW = 1
		}
		if pwH < 1 {
			pwH = 1
		}
		words = append(words, OCRWord{
			Text:    pw.Text,
			Line:    pw.Line,
			X:       px,
			Y:       py,
			Width:   pwW,
			Height:  pwH,
			CenterX: px + pwW/2,
			CenterY: py + pwH/2,
		})
	}

	return &OCRResult{
		Text:     strings.TrimSpace(parsed.Text),
		Words:    words,
		Engine:   "winrt",
		Language: w.lang,
	}, nil
}

// RecognizeOCR runs zero-dependency native Windows WinRT OCR on img and maps all
// recognized word bounding boxes back to physical desktop coordinates.
func (b *windowsBackend) RecognizeOCR(ctx context.Context, img []byte, originX, originY int, scaleX, scaleY float64) (*OCRResult, error) {
	return b.ocr.recognize(ctx, img, originX, originY, scaleX, scaleY)
}
