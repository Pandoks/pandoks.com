package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	maxClips       = 64      // what the server stores for one owner
	maxActiveJobs  = 4       // what the server runs for one owner
	maxRecordBytes = 1 << 10 // the longest record has 236

	// NOTE: -xerror stops on FFmpeg errors, though some damaged clips only cause warnings, and the thread and lookahead limits keep 4K within the worker's 2 CPUs and 2 GiB.
	encodeScript = `exec ffmpeg -nostdin -hide_banner -loglevel warning -xerror -abort_on empty_output_stream -threads 2 -i clip ` +
		`-map 0:V:0 -map '0:a:0?' -vf 'pad=ceil(iw/2)*2:ceil(ih/2)*2' -c:v libx264 -threads 2 -rc-lookahead 20 -crf 20 -pix_fmt yuv420p ` +
		`-c:a aac -b:a 192k -movflags +faststart -f mp4 "$RUN_OUTPUT"`
)

type clip struct {
	source, output, record string
	input                  string // SHA-256 of the job archive, so of the FFmpeg command and the clip
	job                    string
	recorded               string // SHA-256 of the job's output, if a record without its clip names the job
}

// clipRecord is saved next to a finished clip, which then stays usable after its job is deleted.
type clipRecord struct {
	Job          string `json:"job"`
	InputSHA256  string `json:"inputSHA256"`
	OutputSHA256 string `json:"outputSHA256"`
}

type encoder struct {
	*client
	job     submission
	partial string // directory for downloads that are not verified yet
	active  []clip
	saved   int
}

type byteCounter int64

func (count *byteCounter) Write(chunk []byte) (int, error) {
	*count += byteCounter(len(chunk))
	return len(chunk), nil
}

func videoCommand(ctx context.Context, c *client, args []string) (err error) {
	job := submission{tool: "command", target: "cluster"}
	flags := newFlagSet()
	timeoutFlag(flags, &job)
	out := flags.String("out", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *out == "" || flags.NArg() == 0 || flags.NArg() > maxClips {
		return fmt.Errorf("video needs --out DIR and then 1 to %d clips", maxClips)
	}

	pending, kept, err := checkClips(ctx, *out, flags.Args())
	if err != nil {
		return err
	}
	for _, clip := range kept {
		fmt.Fprintf(os.Stderr, "compute: %q is already encoded\n", clip.source)
		fmt.Println(clip.output)
	}
	if len(pending) == 0 {
		return nil
	}
	partial, err := os.MkdirTemp(*out, ".compute-*")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(partial)) }()

	enc := &encoder{client: c, job: job, partial: partial}
	hasStarted := false
	for _, clip := range pending {
		mayHaveStarted, err := enc.start(ctx, clip)
		hasStarted = hasStarted || mayHaveStarted
		if err != nil {
			outcome := "was not submitted"
			if mayHaveStarted {
				outcome = "may have been submitted"
			}
			fmt.Fprintf(os.Stderr, "compute: %q %s: %v\n", clip.source, outcome, err)
			break
		}
	}
	for len(enc.active) > 0 {
		enc.finishOldest(ctx)
	}
	advice := "no job was started"
	if hasStarted {
		advice = "repeat the same command to continue with the jobs it started"
	}
	if enc.saved < len(pending) {
		return fmt.Errorf("%d of %d clips are not saved; %s", len(pending)-enc.saved, flags.NArg(), advice)
	}
	return nil
}

func checkClips(ctx context.Context, out string, sources []string) (pending, kept []clip, err error) {
	outputs := map[string]string{}
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		base := filepath.Base(source)
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		isUnprintable := func(r rune) bool { return !unicode.IsGraphic(r) }
		if stem == "" || !utf8.ValidString(stem) || strings.ContainsFunc(stem, isUnprintable) {
			return nil, nil, fmt.Errorf("%q cannot name an MP4 file; rename the clip", source)
		}
		output := filepath.Join(out, stem+".mp4")
		if separator := string(filepath.Separator); strings.Contains(out, "..") {
			// NOTE: filepath.Join would clean "link/.." into a directory other than the requested one.
			output = strings.TrimSuffix(out, separator) + separator + stem + ".mp4"
		}
		folded := strings.ToLower(output)
		if other, taken := outputs[folded]; taken {
			return nil, nil, fmt.Errorf("%q and %q would both be saved as %q", other, source, output)
		}
		outputs[folded] = source

		input, err := writeClipInput(io.Discard, source)
		if err != nil {
			return nil, nil, fmt.Errorf("%q: %w", source, err)
		}
		clip := clip{source: source, output: output, record: output + ".json", input: input}

		// NOTE: "missing/.." cannot be checked for existing files until "missing" exists.
		if err := os.MkdirAll(out, 0o755); err != nil { // #nosec G301 -- an ordinary directory for the caller's own videos
			return nil, nil, err
		}
		record, isSaved, err := clip.findSaved(ctx)
		if err != nil {
			return nil, nil, err
		}
		if isSaved {
			kept = append(kept, clip)
		} else {
			clip.job, clip.recorded = record.Job, record.OutputSHA256
			pending = append(pending, clip)
		}
	}
	return pending, kept, nil
}

func writeClipInput(target io.Writer, source string) (digest string, err error) {
	file, size, err := openRegular(source)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hash, written := sha256.New(), byteCounter(0)
	input, err := newArchive(io.MultiWriter(target, hash, &written), []string{"sh", "-c", encodeScript})
	if err != nil {
		return "", err
	}
	if err := input.addProjectFile("clip", false, size, io.LimitReader(file, size)); err != nil {
		return "", err
	}
	if err := input.tar.Close(); err != nil {
		return "", err
	}
	if written > maxInputBytes {
		return "", errInputTooLarge
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// findSaved also returns the record of a clip whose MP4 is missing.
func (clip clip) findSaved(ctx context.Context) (record clipRecord, isSaved bool, err error) {
	record, err = clip.readRecord()
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return record, false, err
	}
	isRecorded := err == nil

	if _, err := os.Lstat(clip.output); errors.Is(err, fs.ErrNotExist) {
		if isRecorded && record.InputSHA256 != clip.input {
			return record, false, fmt.Errorf("%q already exists and records another clip than %q; move it or choose another --out", clip.record, clip.source)
		}
		return record, false, nil
	} else if err != nil {
		return record, false, err
	}
	err = clip.checkSaved(ctx, record)
	return record, err == nil, err
}

// checkSaved reads both files back, since another app can change them while they are copied.
func (clip clip) checkSaved(ctx context.Context, record clipRecord) error {
	isFinished := false
	if record.InputSHA256 == clip.input {
		digest, err := hashFile(clip.output)
		if err == nil && digest != record.OutputSHA256 {
			if err := waitWhileGrowing(ctx, clip.output); err != nil {
				return err
			}
			digest, err = hashFile(clip.output)
		}
		if err != nil {
			return err
		}
		isFinished = digest == record.OutputSHA256
	}
	if !isFinished {
		return fmt.Errorf("%q already exists and is not the finished encoding of %q; move it or choose another --out", clip.output, clip.source)
	}
	return clip.checkRecord(ctx, record)
}

func (clip clip) checkRecord(ctx context.Context, record clipRecord) error {
	existing, err := clip.readRecord()
	if err != nil || existing != record {
		if err := waitWhileGrowing(ctx, clip.record); err != nil {
			return err
		}
		existing, err = clip.readRecord()
	}
	if err == nil && existing != record {
		err = fmt.Errorf("%q already exists and records another job than %s; move it or choose another --out", clip.record, record.Job)
	}
	return err
}

func (clip clip) readRecord() (record clipRecord, err error) {
	file, _, err := openRegular(clip.record)
	if err != nil {
		return record, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxRecordBytes+1))
	if err != nil {
		return record, err
	}
	if len(data) > maxRecordBytes || json.Unmarshal(data, &record, json.RejectUnknownMembers(true)) != nil || !runNameRe.MatchString(record.Job) || !sha256Re.MatchString(record.OutputSHA256) {
		return record, fmt.Errorf("%q already exists and is not a record of compute video; choose another --out", clip.record)
	}
	return record, nil
}

func hashFile(path string) (string, error) {
	file, _, err := openRegular(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	_, err = io.Copy(digest, io.LimitReader(file, maxOutputBytes+1))
	return hex.EncodeToString(digest.Sum(nil)), err
}

// start derives the key from the job itself, so repeating it at any time finds the first job instead of encoding again.
func (enc *encoder) start(ctx context.Context, clip clip) (mayHaveStarted bool, err error) {
	job := enc.job
	key := sha256.Sum256(fmt.Appendf(nil, "compute video %s %s", job.timeout, clip.input))
	job.key = hex.EncodeToString(key[:16])
	for len(enc.active) >= maxActiveJobs {
		enc.finishOldest(ctx)
	}
	if clip.recorded != "" {
		enc.active = append(enc.active, clip)
		return false, nil
	}

	err = withTempFile(func(input *os.File) error {
		digest, err := writeClipInput(input, clip.source)
		if err != nil {
			return err
		}
		if digest != clip.input {
			return errors.New("the clip changed while it was read")
		}

		lastAnswer, isQueued := time.Now(), false
		for ctx.Err() == nil {
			name, err := enc.submit(ctx, job, input)
			if err == nil {
				fmt.Fprintf(os.Stderr, "compute: %q is %s\n", clip.source, name)
				clip.job = name
				enc.active = append(enc.active, clip)
				mayHaveStarted = true
				return nil
			}

			status, _ := errors.AsType[statusError](err)
			_, isLost := errors.AsType[lostReplyError](err)
			isBusy := status.code == http.StatusTooManyRequests
			isFull := status.code == http.StatusInsufficientStorage
			isStoring := status.code == http.StatusConflict // an earlier attempt is still being stored under this key
			mayHaveStarted = mayHaveStarted || isLost || isStoring
			canRetry := isLost || isStoring || mayHaveStarted && status.code == 0
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case (isBusy || isFull) && len(enc.active) > 0:
				enc.finishOldest(ctx)
				lastAnswer = time.Now()
				continue
			case isBusy:
				if !isQueued {
					fmt.Fprintf(os.Stderr, "compute: %q is waiting: %v\n", clip.source, err)
				}
				lastAnswer, isQueued = time.Now(), true
			case !canRetry || time.Since(lastAnswer) > maxOutage:
				return err
			}
			select {
			case <-ctx.Done():
			case <-time.After(pollInterval):
			}
		}
		return ctx.Err()
	})
	return mayHaveStarted, err
}

func (enc *encoder) finishOldest(ctx context.Context) {
	clip := enc.active[0]
	enc.active = enc.active[1:]
	if err := enc.save(ctx, clip); err != nil {
		fmt.Fprintf(os.Stderr, "compute: %q: %v\n", clip.source, err)
		return
	}
	enc.saved++
	fmt.Println(clip.output)
}

func (enc *encoder) save(ctx context.Context, clip clip) error {
	job, err := enc.waitUntilFinished(ctx, clip.job)
	if status, _ := errors.AsType[statusError](err); status.code == http.StatusNotFound && clip.recorded != "" {
		return fmt.Errorf("%w; the recorded job %s is gone, so move %q aside before encoding the clip again", err, clip.job, clip.record)
	}
	if err != nil {
		return err
	}
	if job.Phase != "Succeeded" {
		enc.finish(ctx, os.Stderr, clip.job, job)
		return fmt.Errorf("not encoded; to try it again, run \"compute delete %s\" first", clip.job)
	}
	if clip.recorded != "" && job.OutputSHA256 != clip.recorded {
		return fmt.Errorf("%s has another output than %q records; move that file aside before encoding the clip again", clip.job, clip.record)
	}

	partial := enc.partial + string(filepath.Separator) + filepath.Base(clip.output) // not cleaned, like clip.output
	digest, err := enc.saveOutput(ctx, clip.job, partial)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(partial) }()
	verified, err := os.Open(partial) // #nosec G304 -- this run's own download
	if err != nil {
		return err
	}
	defer func() { _ = verified.Close() }()
	return clip.publish(ctx, verified, digest)
}

func (clip clip) publish(ctx context.Context, content io.Reader, digest string) error {
	record := clipRecord{clip.job, clip.input, digest}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}

	// The record goes first, since a clip without one would look like someone else's file.
	if err := saveNew(clip.record, bytes.NewReader(data)); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := clip.checkRecord(ctx, record); err != nil {
		return err
	}
	if err := saveNew(clip.output, content); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return clip.checkSaved(ctx, record)
}

// saveNew copies because exFAT has no hard links and a rename could replace someone else's file.
func saveNew(path string, content io.Reader) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- the caller chooses where to save
	if err != nil {
		return err
	}
	_, err = io.Copy(file, content)
	created, statErr := file.Stat()
	if err := errors.Join(err, statErr, file.Close()); err != nil {
		if current, statErr := os.Lstat(path); statErr == nil && os.SameFile(created, current) {
			err = errors.Join(err, os.Remove(path))
		}
		return err
	}
	return nil
}

// waitWhileGrowing lets another run of the same command finish its copy.
func waitWhileGrowing(ctx context.Context, path string) error {
	deadline := time.After(maxOutage)
	for size := int64(-1); ; {
		info, err := os.Stat(path)
		if err != nil || info.Size() == size {
			return err
		}
		size = info.Size()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return nil
		case <-time.After(time.Second):
		}
	}
}
