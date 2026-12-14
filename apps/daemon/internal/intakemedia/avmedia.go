package intakemedia

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"strconv"
	"strings"
)

func readAudio(ctx context.Context, path string, mime string, query Query, opts Options, name string) (Result, error) {
	segments, err := runTranscribe(ctx, path, query, opts)
	if err != nil {
		return Result{}, err
	}
	return audioResult(segments, query, name, KindAudio, mime), nil
}

func audioResult(segments []Segment, query Query, name string, kind string, mime string) Result {
	coveredStart, coveredEnd := segmentSpan(segments)
	unread := audioUnread(segments, query)
	return Result{
		Kind:     kind,
		MIME:     mime,
		Locator:  fmt.Sprintf("%s#%d-%dms", name, coveredStart, coveredEnd),
		Segments: segments,
		Unread:   unread,
		Partial:  len(unread) > 0,
	}
}

func audioUnread(segments []Segment, query Query) []string {
	var entries []string
	if query.StartMS > 0 {
		entries = append(entries, fmt.Sprintf("audio 0-%dms before the requested window was not read", query.StartMS))
	}
	if query.EndMS > 0 {
		entries = append(entries, fmt.Sprintf("audio %dms and later was not requested and remains unread", query.EndMS))
	}
	if segments[0].StartMS > query.StartMS {
		entries = append(entries, fmt.Sprintf("audio %d-%dms before the first segment is uncovered", query.StartMS, segments[0].StartMS))
	}
	for index := 1; index < len(segments); index++ {
		if segments[index-1].EndMS < segments[index].StartMS {
			entries = append(entries, fmt.Sprintf("audio %d-%dms between segments is uncovered", segments[index-1].EndMS, segments[index].StartMS))
		}
	}
	lastEnd := segments[len(segments)-1].EndMS
	if query.EndMS > 0 && lastEnd < query.EndMS {
		entries = append(entries, fmt.Sprintf("audio %d-%dms after the last segment is uncovered", lastEnd, query.EndMS))
	}
	for _, segment := range segments {
		if segment.Unclear {
			entries = append(entries, fmt.Sprintf("audio %d-%dms is unclear", segment.StartMS, segment.EndMS))
		}
	}
	return entries
}

func runTranscribe(ctx context.Context, path string, query Query, opts Options) ([]Segment, error) {
	if len(opts.TranscribeCommand) == 0 {
		return nil, &Error{Phase: "transcribe", Cause: "no transcribe command configured"}
	}
	argv := make([]string, 0, len(opts.TranscribeCommand)+3)
	argv = append(argv, opts.TranscribeCommand...)
	argv = append(argv, path, strconv.FormatInt(query.StartMS, 10), strconv.FormatInt(query.EndMS, 10))
	stdout, err := runTool(ctx, "transcribe", "transcriber", argv, maxSegmentOutput, path, opts.TranscribeCommand[0])
	if err != nil {
		return nil, err
	}
	var raw []Segment
	if jsonErr := json.Unmarshal(stdout, &raw); jsonErr != nil {
		return nil, &Error{Phase: "transcribe", Cause: sanitize("invalid transcription JSON", path)}
	}
	if len(raw) == 0 {
		return nil, &Error{Phase: "transcribe", Cause: "empty transcription output"}
	}
	previousStart := int64(-1)
	for _, item := range raw {
		if item.StartMS < 0 || item.EndMS <= item.StartMS {
			return nil, &Error{Phase: "transcribe", Cause: "transcription segment has no positive duration"}
		}
		if strings.TrimSpace(item.Text) == "" && !item.Unclear {
			return nil, &Error{Phase: "transcribe", Cause: fmt.Sprintf("segment %d-%dms has empty text without an unclear flag", item.StartMS, item.EndMS)}
		}
		if item.StartMS < query.StartMS || (query.EndMS > 0 && item.EndMS > query.EndMS) {
			return nil, &Error{Phase: "transcribe", Cause: fmt.Sprintf("segment %d-%dms is outside the requested window", item.StartMS, item.EndMS)}
		}
		if previousStart >= 0 && item.StartMS < previousStart {
			return nil, &Error{Phase: "transcribe", Cause: "transcription segments are not in time order"}
		}
		previousStart = item.StartMS
	}
	return raw, nil
}

func readVideo(ctx context.Context, path string, mime string, query Query, opts Options, name string) (Result, error) {
	hasAudio, hasVideo, probeErr := probeStreams(ctx, path)
	if probeErr == nil && !hasAudio && !hasVideo {
		return Result{}, &Error{Phase: "probe", Cause: "ffprobe found no audio or video streams"}
	}
	if probeErr == nil && !hasVideo {
		audioMime := strings.Replace(mime, "video/", "audio/", 1)
		if mime == "video/quicktime" {
			audioMime = "audio/mp4"
		}
		segments, transcribeErr := runTranscribe(ctx, path, query, opts)
		if transcribeErr != nil {
			return Result{}, transcribeErr
		}
		return audioResult(segments, query, name, KindAudio, audioMime), nil
	}
	frameBytes, frameErr := extractFrame(ctx, path, query.StartMS)
	if frameErr != nil {
		return Result{}, frameErr
	}
	unread := []string{
		fmt.Sprintf("video frames other than the sample near %dms were not inspected", query.StartMS),
	}
	var segments []Segment
	if !query.Transcribe {
		unread = append(unread, "audio was not transcribed for this read")
	} else if probeErr != nil {
		unread = append(unread, "audio: "+errorSummary(probeErr))
	} else if !hasAudio {
		unread = append(unread, "audio: no audio track")
	} else {
		transcribed, transcribeErr := runTranscribe(ctx, path, query, opts)
		if transcribeErr != nil {
			unread = append(unread, "audio: "+errorSummary(transcribeErr))
		} else {
			segments = transcribed
			unread = append(unread, audioUnread(segments, query)...)
		}
	}
	return Result{
		Kind:     KindVideo,
		MIME:     mimePNG,
		Data:     frameBytes,
		Locator:  fmt.Sprintf("%s#sample@%dms", name, query.StartMS),
		Segments: segments,
		Unread:   unread,
		Partial:  true,
	}, nil
}

func probeStreams(ctx context.Context, path string) (bool, bool, error) {
	hasAudio, audioErr := probeStream(ctx, path, "a")
	if audioErr != nil {
		return false, false, audioErr
	}
	hasVideo, videoErr := probeStream(ctx, path, "v")
	if videoErr != nil {
		return false, false, videoErr
	}
	return hasAudio, hasVideo, nil
}

func probeStream(ctx context.Context, path string, selection string) (bool, error) {
	argv := []string{"ffprobe", "-v", "error", "-select_streams", selection, "-show_entries", "stream=index", "-of", "csv=p=0", path}
	stdout, err := runTool(ctx, "probe", "ffprobe", argv, 4096, path)
	if err != nil {
		return false, err
	}
	return len(bytes.TrimSpace(stdout)) > 0, nil
}

func extractFrame(ctx context.Context, path string, startMS int64) ([]byte, error) {
	seconds := strconv.FormatInt(startMS/1000, 10) + "." + fmt.Sprintf("%03d", startMS%1000)
	argv := []string{"ffmpeg", "-v", "error", "-ss", seconds, "-i", path, "-frames:v", "1", "-f", "image2pipe", "-vcodec", "png", "pipe:1"}
	stdout, err := runTool(ctx, "frame", "ffmpeg", argv, maxCommandStdout, path)
	if err != nil {
		return nil, err
	}
	return validatedPNG(stdout, "frame")
}

func validatedPNG(data []byte, phase string) ([]byte, error) {
	config, decodeErr := png.DecodeConfig(bytes.NewReader(data))
	if decodeErr != nil {
		return nil, &Error{Phase: phase, Cause: "tool produced no decodable PNG"}
	}
	if config.Width*config.Height > maxDecodePixels {
		return nil, &Error{Phase: phase, Cause: fmt.Sprintf("tool PNG exceeds %d pixels", maxDecodePixels)}
	}
	if _, fullErr := png.Decode(bytes.NewReader(data)); fullErr != nil {
		return nil, &Error{Phase: phase, Cause: "tool PNG is truncated or undecodable"}
	}
	return data, nil
}
