package main

import (
	"archive/tar"
	"bytes"
	"embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	control "github.com/moby/buildkit/api/services/control"
	"google.golang.org/protobuf/proto"
)

//go:embed templates/report.html.tmpl
var templatesFS embed.FS

// --------------------------
// OCI layout models (minimal)
// --------------------------

type ociIndex struct {
	Manifests []descriptor `json:"manifests"`
}
type ociManifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        descriptor   `json:"config"`
	Layers        []descriptor `json:"layers"`
}
type descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// BuildKit history record in config JSON (minimal)
type buildHistoryRecord struct {
	Ref             string `json:"Ref"`
	CreatedAt       any    `json:"CreatedAt"`   // {seconds,nanos} or string
	CompletedAt     any    `json:"CompletedAt"` // {seconds,nanos} or string
	DefaultPlatform string `json:"DefaultPlatform"`

	NumCachedSteps    int `json:"numCachedSteps"`
	NumTotalSteps     int `json:"numTotalSteps"`
	NumCompletedSteps int `json:"numCompletedSteps"`
}

// --------------------------
// OTLP span model (minimal)
// --------------------------

type otlpSpan struct {
	Name       string         `json:"Name"`
	StartTime  string         `json:"StartTime"`
	EndTime    string         `json:"EndTime"`
	Attributes []otlpAttrPair `json:"Attributes"`
	Events     []any          `json:"Events"`
}

type otlpAttrPair struct {
	Key   string    `json:"Key"`
	Value otlpValue `json:"Value"`
}
type otlpValue struct {
	Type  string `json:"Type"`
	Value any    `json:"Value"`
}

func (s otlpSpan) AttrString(key string) (string, bool) {
	for _, a := range s.Attributes {
		if a.Key != key {
			continue
		}
		if v, ok := a.Value.Value.(string); ok {
			return v, true
		}
	}
	return "", false
}

// --------------------------
// Report rows
// --------------------------

type stepRow struct {
	Target      string
	Step        *int
	TotalSteps  *int
	Instruction string

	Start      time.Time
	End        time.Time
	DurationMS float64

	Cached bool
}

type report struct {
	SourceFile string
	Ref        string

	Platform string
	Started  string
	Ended    string
	WallSec  float64

	NumCached    int
	NumTotal     int
	NumCompleted int

	Rows []stepRow
}

// --------------------------
// Main
// --------------------------

func main() {
	in := flag.String("in", "", "Input .dockerbuild file (OCI layout tar)")
	out := flag.String("out", "buildkit_report.html", "Output report path")
	format := flag.String("format", "html", "Report format: html or md")
	flag.Parse()

	if *in == "" {
		_, _ = fmt.Fprintln(os.Stderr, "usage: dockerbuild-report -in file.dockerbuild [-out report.html] [-format html|md]")
		os.Exit(2)
	}

	rep, err := buildReport(*in)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	if err := writeReport(*out, *format, rep); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "error writing report:", err)
		os.Exit(1)
	}
	fmt.Println("wrote:", *out)
}

// --------------------------
// Core pipeline
// --------------------------

func buildReport(path string) (*report, error) {
	blobs, err := readTarToMap(path)
	if err != nil {
		return nil, err
	}

	// index.json -> manifest
	var idx ociIndex
	if err := json.Unmarshal(blobs["index.json"], &idx); err != nil {
		return nil, fmt.Errorf("parse index.json: %w", err)
	}
	if len(idx.Manifests) == 0 {
		return nil, errors.New("index.json: no manifests")
	}

	manifestBytes, ok := blobs[blobPath(idx.Manifests[0].Digest)]
	if !ok {
		return nil, fmt.Errorf("manifest blob not found: %s", idx.Manifests[0].Digest)
	}
	var man ociManifest
	if err := json.Unmarshal(manifestBytes, &man); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}

	// config = history record
	cfgBytes, ok := blobs[blobPath(man.Config.Digest)]
	if !ok {
		return nil, fmt.Errorf("config blob not found: %s", man.Config.Digest)
	}
	var cfg buildHistoryRecord
	if err := json.Unmarshal(cfgBytes, &cfg); err != nil {
		return nil, fmt.Errorf("parse config/history record: %w", err)
	}

	// locate layers
	var otlpDesc, statusDesc *descriptor
	for i := range man.Layers {
		switch man.Layers[i].MediaType {
		case "application/vnd.buildkit.otlp.json.v0":
			otlpDesc = &man.Layers[i]
		case "application/vnd.buildkit.status.v0":
			statusDesc = &man.Layers[i]
		}
	}
	if otlpDesc == nil {
		return nil, errors.New("missing layer application/vnd.buildkit.otlp.json.v0")
	}
	if statusDesc == nil {
		return nil, errors.New("missing layer application/vnd.buildkit.status.v0")
	}

	otlpBytes, ok := blobs[blobPath(otlpDesc.Digest)]
	if !ok {
		return nil, fmt.Errorf("otlp blob not found: %s", otlpDesc.Digest)
	}
	statusBytes, ok := blobs[blobPath(statusDesc.Digest)]
	if !ok {
		return nil, fmt.Errorf("status blob not found: %s", statusDesc.Digest)
	}

	spans, err := parseOTLPConcatenatedJSON(otlpBytes)
	if err != nil {
		return nil, fmt.Errorf("parse otlp json: %w", err)
	}

	statuses, err := parseStatus(statusBytes)
	if err != nil {
		return nil, fmt.Errorf("parse status protobuf: %w", err)
	}

	vertexCached := map[string]bool{}
	for _, st := range statuses {
		for _, v := range st.GetVertexes() {
			vertexCached[v.GetDigest()] = v.GetCached()
		}
	}

	rows := buildRows(spans, vertexCached)

	started := parseTimestampAny(cfg.CreatedAt)
	ended := parseTimestampAny(cfg.CompletedAt)
	wall := ended.Sub(started).Seconds()

	return &report{
		SourceFile:   path,
		Ref:          cfg.Ref,
		Platform:     cfg.DefaultPlatform,
		Started:      started.Format(time.RFC3339Nano),
		Ended:        ended.Format(time.RFC3339Nano),
		WallSec:      wall,
		NumCached:    cfg.NumCachedSteps,
		NumTotal:     cfg.NumTotalSteps,
		NumCompleted: cfg.NumCompletedSteps,
		Rows:         rows,
	}, nil
}

// --------------------------
// Join logic (OTLP spans -> rows)
// --------------------------

var stepRe = regexp.MustCompile(`^\[(?P<target>[^]]+?)\s+(?P<step>\d+)\s*/\s*(?P<total>\d+)]\s+(?P<instr>.+)$`)
var internalRe = regexp.MustCompile(`^\[(?P<target>internal)]\s+(?P<instr>.+)$`)

func buildRows(spans []otlpSpan, vertexCached map[string]bool) []stepRow {
	rows := make([]stepRow, 0, len(spans))

	for _, sp := range spans {
		if !strings.HasPrefix(sp.Name, "[") {
			continue
		}

		target := "other"
		var stepPtr, totalPtr *int
		instr := strings.Trim(sp.Name, "[]")

		if m := stepRe.FindStringSubmatch(sp.Name); m != nil {
			target = strings.TrimSpace(m[stepRe.SubexpIndex("target")])
			step := mustAtoi(m[stepRe.SubexpIndex("step")])
			total := mustAtoi(m[stepRe.SubexpIndex("total")])
			stepPtr, totalPtr = &step, &total
			instr = strings.TrimSpace(m[stepRe.SubexpIndex("instr")])
		} else if m := internalRe.FindStringSubmatch(sp.Name); m != nil {
			target = "internal"
			instr = strings.TrimSpace(m[internalRe.SubexpIndex("instr")])
		}

		st, err1 := time.Parse(time.RFC3339Nano, sp.StartTime)
		en, err2 := time.Parse(time.RFC3339Nano, sp.EndTime)
		if err1 != nil || err2 != nil {
			continue
		}

		vertex, _ := sp.AttrString("vertex")
		cached := false
		if vertex != "" {
			cached = vertexCached[vertex]
		}

		durMS := float64(en.Sub(st)) / float64(time.Millisecond)

		rows = append(rows, stepRow{
			Target:      target,
			Step:        stepPtr,
			TotalSteps:  totalPtr,
			Instruction: instr,
			Start:       st,
			End:         en,
			DurationMS:  durMS,
			Cached:      cached,
		})
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Target != rows[j].Target {
			return rows[i].Target < rows[j].Target
		}
		si := intPtrOr(rows[i].Step, 1<<30)
		sj := intPtrOr(rows[j].Step, 1<<30)
		if si != sj {
			return si < sj
		}
		return rows[i].Start.Before(rows[j].Start)
	})

	return rows
}

// --------------------------
// Parsing helpers
// --------------------------

func parseOTLPConcatenatedJSON(b []byte) ([]otlpSpan, error) {
	// OTLP layer is multiple JSON objects appended back-to-back.
	dec := json.NewDecoder(bytes.NewReader(b))
	var out []otlpSpan
	for {
		var sp otlpSpan
		err := dec.Decode(&sp)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, sp)
	}
	return out, nil
}

func parseStatus(b []byte) ([]*control.StatusResponse, error) {
	// BuildKit status layer varies:
	// 1) sometimes a single protobuf message
	// 2) sometimes 4-byte little-endian length framed
	// 3) sometimes uvarint length framed
	if msgs, err := parseStatusSingle(b); err == nil {
		return msgs, nil
	}
	if msgs, err := parseStatusLE32Frames(b); err == nil {
		return msgs, nil
	}
	if msgs, err := parseStatusUvarintFrames(b); err == nil {
		return msgs, nil
	}
	return nil, errors.New("status protobuf: could not decode (single, le32-framed, or uvarint-framed)")
}

func parseStatusSingle(b []byte) ([]*control.StatusResponse, error) {
	var msg control.StatusResponse
	if err := proto.Unmarshal(b, &msg); err != nil {
		return nil, err
	}
	return []*control.StatusResponse{&msg}, nil
}

func parseStatusLE32Frames(b []byte) ([]*control.StatusResponse, error) {
	r := bytes.NewReader(b)
	var out []*control.StatusResponse

	for {
		var n uint32
		if err := binary.Read(r, binary.LittleEndian, &n); err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if n == 0 {
			continue
		}
		if uint64(n) > uint64(r.Len()) {
			return nil, fmt.Errorf("le32 frame length %d exceeds remaining %d", n, r.Len())
		}

		frame := make([]byte, n)
		if _, err := io.ReadFull(r, frame); err != nil {
			return nil, err
		}

		var msg control.StatusResponse
		if err := proto.Unmarshal(frame, &msg); err != nil {
			return nil, err
		}
		out = append(out, &msg)
	}

	if len(out) == 0 {
		return nil, errors.New("no le32-framed messages")
	}
	return out, nil
}

func parseStatusUvarintFrames(b []byte) ([]*control.StatusResponse, error) {
	r := bytes.NewReader(b)
	var out []*control.StatusResponse

	for {
		n, err := binary.ReadUvarint(&byteReader{r: r})
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}
		if n == 0 {
			continue
		}
		if n > uint64(r.Len()) {
			return nil, fmt.Errorf("uvarint frame length %d exceeds remaining %d", n, r.Len())
		}

		frame := make([]byte, n)
		if _, err := io.ReadFull(r, frame); err != nil {
			return nil, err
		}

		var msg control.StatusResponse
		if err := proto.Unmarshal(frame, &msg); err != nil {
			return nil, err
		}
		out = append(out, &msg)
	}

	if len(out) == 0 {
		return nil, errors.New("no uvarint-framed messages")
	}
	return out, nil
}

type byteReader struct{ r *bytes.Reader }

func (br *byteReader) ReadByte() (byte, error) { return br.r.ReadByte() }

func readTarToMap(path string) (map[string][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func(f *os.File) {
		_ = f.Close()
	}(f)

	tr := tar.NewReader(f)
	out := map[string][]byte{}

	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		buf, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out[h.Name] = buf
	}
	return out, nil
}

func blobPath(digest string) string {
	parts := strings.SplitN(digest, ":", 2)
	if len(parts) != 2 {
		return ""
	}
	return "blobs/" + parts[0] + "/" + parts[1]
}

func parseTimestampAny(v any) time.Time {
	switch t := v.(type) {
	case string:
		tt, err := time.Parse(time.RFC3339Nano, strings.ReplaceAll(t, "Z", "+00:00"))
		if err == nil {
			return tt
		}
	case map[string]any:
		sec, _ := t["seconds"].(float64)
		nanos, _ := t["nanos"].(float64)
		return time.Unix(int64(sec), int64(nanos)).UTC()
	}
	return time.Time{}
}

func mustAtoi(s string) int {
	n := 0
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			break
		}
		n = n*10 + int(ch-'0')
	}
	return n
}

func intPtrOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

// --------------------------
// HTML output
// --------------------------

func writeReport(path, format string, r *report) error {
	var tplName, tplFile string
	switch format {
	case "md":
		tplName = "report-md"
		tplFile = "templates/report.md.tmpl"
	case "html":
		tplName = "report"
		tplFile = "templates/report.html.tmpl"
	default:
		return fmt.Errorf("unknown format: %s", format)
	}
	tplBytes, err := templatesFS.ReadFile(tplFile)
	if err != nil {
		return err
	}
	tpl := template.Must(template.New(tplName).Parse(string(tplBytes)))

	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func(f *os.File) {
		_ = f.Close()
	}(f)

	return tpl.Execute(f, r)
}
