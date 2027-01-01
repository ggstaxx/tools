package verdict

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ggstaxx/tools/internal/cachelock"
)

type CheckMode string

const (
	CheckShadow   CheckMode = "shadow"
	CheckSpot     CheckMode = "spot"
	CheckTrust    CheckMode = "trust"
	maxCompressed           = 32 << 20
	maxExpanded             = 128 << 20
)

// PortableBundle detects accidental corruption via SHA-256 of the canonical
// JSON rows array. Anyone can recompute the envelope. Only accept trusted
// producers (e.g. protected main CI), never untrusted PR artifacts.
type PortableBundle struct {
	SchemaVersion  int       `json:"schema_version"`
	FormatVersion  int       `json:"format_version"`
	KeyDomain      string    `json:"key_domain"`
	Rows           []PassRow `json:"rows"`
	EnvelopeSHA256 string    `json:"envelope_sha256"`
}

func envelope(rows []PassRow) (string, error) {
	b, err := json.Marshal(rows)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(b)), nil
}

// All fields of these versioned records are mandatory. Check exact field
// spelling and uniqueness before encoding/json can fold or overwrite keys.
func decodeStrict(data []byte, out any) error {
	if !utf8.Valid(data) {
		return fmt.Errorf("invalid UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSON(d, reflect.TypeOf(out).Elem()); err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func checkJSON(d *json.Decoder, typ reflect.Type) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch typ.Kind() {
	case reflect.Slice:
		if tok != json.Delim('[') {
			return fmt.Errorf("expected array")
		}
		for d.More() {
			if err := checkJSON(d, typ.Elem()); err != nil {
				return err
			}
		}
	case reflect.Struct:
		if tok != json.Delim('{') {
			return fmt.Errorf("expected object")
		}
		fields := make(map[string]reflect.Type, typ.NumField())
		for field := range typ.Fields() {
			fields[field.Tag.Get("json")] = field.Type
		}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			t, found := fields[name]
			if !ok || !found {
				return fmt.Errorf("unknown or duplicate field %q", name)
			}
			delete(fields, name)
			if err := checkJSON(d, t); err != nil {
				return err
			}
		}
		if len(fields) != 0 {
			return fmt.Errorf("missing fields in %s", typ)
		}
	default:
		if _, nested := tok.(json.Delim); nested || tok == nil {
			return fmt.Errorf("expected non-null scalar")
		}
		return nil
	}
	_, err = d.Token()
	return err
}

func inspect(path string, allowMissing bool) (os.FileInfo, error) {
	if path == "" || strings.ContainsRune(path, 0) {
		return nil, fmt.Errorf("invalid bundle path")
	}
	info, err := os.Lstat(path)
	if allowMissing && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected regular bundle file %q", path)
	}
	return info, nil
}

// SavePortable accepts an empty inPath when no bundle was imported.
func SavePortable(path, inPath string, rows []PassRow) error {
	out, err := inspect(path, true)
	if err != nil {
		return err
	}
	if inPath != "" {
		in, err := inspect(inPath, false)
		if err != nil {
			return err
		}
		if filepath.Clean(path) == filepath.Clean(inPath) || out != nil && os.SameFile(out, in) {
			return fmt.Errorf("bundle input aliases output")
		}
	}
	ordered := append([]PassRow{}, rows...)
	slices.SortFunc(ordered, func(a, b PassRow) int { return strings.Compare(a.Key, b.Key) })
	unique := ordered[:0]
	for _, row := range ordered {
		if !row.valid() {
			return fmt.Errorf("invalid portable row")
		}
		if len(unique) > 0 && unique[len(unique)-1].Key == row.Key {
			if !reflect.DeepEqual(row, unique[len(unique)-1]) {
				return fmt.Errorf("conflicting portable rows")
			}
			continue
		}
		unique = append(unique, row)
	}
	sum, err := envelope(unique)
	if err != nil {
		return err
	}
	data, err := json.Marshal(PortableBundle{SchemaVersion, FormatVersion, KeyDomain, unique, sum})
	if err != nil {
		return err
	}
	if len(data) > maxExpanded {
		return fmt.Errorf("expanded bundle too large")
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err = gz.Write(data); err != nil {
		return err
	}
	if err = gz.Close(); err != nil {
		return err
	}
	if buf.Len() > maxCompressed {
		return fmt.Errorf("compressed bundle too large")
	}
	return cachelock.AtomicReplace(path, buf.Bytes())
}

func LoadPortable(path string) (*PortableBundle, error) {
	info, err := inspect(path, false)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxCompressed {
		return nil, fmt.Errorf("compressed bundle too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(actual, info) {
		return nil, fmt.Errorf("bundle changed while opening")
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxCompressed+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxCompressed {
		return nil, fmt.Errorf("compressed bundle too large")
	}
	buf := bytes.NewReader(raw)
	gz, err := gzip.NewReader(buf)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	gz.Multistream(false)
	data, err := io.ReadAll(io.LimitReader(gz, maxExpanded+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxExpanded || buf.Len() != 0 {
		return nil, fmt.Errorf("oversized or trailing bundle data")
	}
	var b PortableBundle
	if err = decodeStrict(data, &b); err != nil {
		return nil, err
	}
	if b.SchemaVersion != SchemaVersion || b.FormatVersion != FormatVersion || b.KeyDomain != KeyDomain {
		return nil, fmt.Errorf("incompatible verdict bundle")
	}
	for i, row := range b.Rows {
		if !row.valid() || i > 0 && row.Key <= b.Rows[i-1].Key {
			return nil, fmt.Errorf("invalid portable row %d", i)
		}
	}
	sum, err := envelope(b.Rows)
	if err != nil {
		return nil, err
	}
	if sum != b.EnvelopeSHA256 {
		return nil, fmt.Errorf("bundle checksum mismatch")
	}
	return &b, nil
}

type ProbeResult struct {
	Key                        string
	Hit, Revoked, Verify, Skip bool
	Row                        *PassRow
}

// Probe requires an eligible trace whose cone has been independently
// recomputed and matched by the caller. Only an explicit Skip permits reuse.
func Probe(ctx context.Context, store *Store, portable *PortableBundle, mode CheckMode, spotPercent int, spotSeed string, trace Trace, binDigest string) (ProbeResult, error) {
	result := ProbeResult{Verify: true}
	if store == nil || store.Mode == ModeOff {
		return result, nil
	}
	if !trace.valid() || !validDigest(binDigest) {
		return result, fmt.Errorf("invalid probe input")
	}
	key := ComputeVerdictKey(trace, binDigest)
	result.Key = key
	err := store.lookup(ctx, key, binDigest, func(row *PassRow, blocked bool) error {
		result.Revoked = blocked
		if blocked {
			return nil
		}
		if row == nil && portable != nil {
			i, ok := slices.BinarySearchFunc(portable.Rows, key, func(r PassRow, k string) int { return strings.Compare(r.Key, k) })
			if !ok {
				return nil
			}
			row = &portable.Rows[i]
		}
		if row == nil {
			return nil
		}
		if !row.valid() || row.Key != key || row.BinaryDigest != binDigest || row.ConeDigest != trace.ConeDigest || row.Package != trace.Package || !slices.Equal(row.Tests, trace.Tests) || !slices.Equal(row.CoveredSymbols, trace.CoveredSymbols) {
			return fmt.Errorf("invalid verdict match")
		}
		switch mode {
		case "", CheckShadow:
		case CheckSpot:
			if spotPercent < 0 || spotPercent > 100 {
				return fmt.Errorf("invalid spot percentage")
			}
			result.Verify = IsVerdictSpotSelected(spotSeed, key, spotPercent)
		case CheckTrust:
			result.Verify = false
		default:
			return fmt.Errorf("unknown verdict check mode %q", mode)
		}
		result.Hit = true
		result.Row = row
		result.Skip = !result.Verify
		return nil
	})
	return result, err
}
