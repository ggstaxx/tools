package capability

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"
)

// Keys are package paths optionally followed by a concrete receiver.
// Entries without a receiver never grant methods of the same name.
var pure = map[string]string{
	"bytes":                        "Clone Compare Contains ContainsAny ContainsRune Count Cut CutPrefix CutSuffix Equal EqualFold Fields FieldsFunc HasPrefix HasSuffix Index IndexAny IndexByte IndexFunc IndexRune Join LastIndex LastIndexAny LastIndexByte LastIndexFunc Map NewBuffer NewBufferString NewReader Repeat Replace ReplaceAll Runes Split SplitAfter SplitAfterN SplitN ToLower ToTitle ToUpper ToValidUTF8 Trim TrimFunc TrimLeft TrimLeftFunc TrimPrefix TrimRight TrimRightFunc TrimSpace TrimSuffix",
	"bytes.Buffer":                 "Available AvailableBuffer Bytes Cap Grow Len Next Read ReadByte ReadBytes ReadRune ReadString Reset String Truncate UnreadByte UnreadRune Write WriteByte WriteRune WriteString",
	"bytes.Reader":                 "Len Read ReadAt ReadByte ReadRune Reset Seek Size UnreadByte UnreadRune",
	"cmp":                          "Compare Less Or",
	"errors":                       "New",
	"hash/adler32":                 "Checksum New",
	"hash/crc32":                   "Checksum ChecksumIEEE MakeTable New NewIEEE Update",
	"hash/crc64":                   "Checksum MakeTable New Update",
	"hash/fnv":                     "New32 New32a New64 New64a New128 New128a",
	"math":                         "Abs Acos Acosh Asin Asinh Atan Atan2 Atanh Cbrt Ceil Copysign Cos Cosh Dim Erf Erfc Erfcinv Erfinv Exp Exp2 Expm1 FMA Float32bits Float32frombits Float64bits Float64frombits Floor Frexp Gamma Hypot Ilogb Inf IsInf IsNaN J0 J1 Jn Ldexp Lgamma Log Log10 Log1p Log2 Logb Max Min Mod Modf NaN Nextafter Nextafter32 Pow Pow10 Remainder Round RoundToEven Signbit Sin Sincos Sinh Sqrt Tan Tanh Trunc Y0 Y1 Yn",
	"math/big":                     "NewInt NewFloat NewRat Jacobi",
	"math/big.Int":                 "Abs Add And AndNot Append Binomial Bit BitLen Bits Bytes Cmp CmpAbs Div DivMod Exp FillBytes Float64 GCD Int64 IsInt64 IsUint64 Lsh Mod ModInverse ModSqrt Mul MulRange Neg Not Or ProbablyPrime Quo QuoRem Rem Rsh Set SetBit SetBits SetBytes SetInt64 SetString SetUint64 Sign Sqrt String Sub Text TrailingZeroBits Uint64 Xor",
	"math/big.Rat":                 "Abs Add Cmp Denom Float32 Float64 FloatString Inv IsInt Mul Neg Num Quo RatString Set SetFrac SetFrac64 SetInt SetInt64 SetString Sign String Sub",
	"math/big.Float":               "Abs Add Cmp Float32 Float64 Int64 Mul Neg Quo Set SetFloat64 SetInt SetInt64 SetPrec SetString Sign Sqrt String Sub Text",
	"math/bits":                    "Add Add32 Add64 Div Div32 Div64 LeadingZeros LeadingZeros8 LeadingZeros16 LeadingZeros32 LeadingZeros64 Len Len8 Len16 Len32 Len64 Mul Mul32 Mul64 OnesCount OnesCount8 OnesCount16 OnesCount32 OnesCount64 Rem Rem32 Rem64 Reverse Reverse8 Reverse16 Reverse32 Reverse64 ReverseBytes ReverseBytes16 ReverseBytes32 ReverseBytes64 RotateLeft RotateLeft8 RotateLeft16 RotateLeft32 RotateLeft64 Sub Sub32 Sub64 TrailingZeros TrailingZeros8 TrailingZeros16 TrailingZeros32 TrailingZeros64",
	"math/cmplx":                   "Abs Acos Acosh Asin Asinh Atan Atanh Conj Cos Cosh Cot Exp Inf IsInf IsNaN Log Log10 NaN Phase Polar Pow Rect Sin Sinh Sqrt Tan Tanh",
	"path":                         "Base Clean Dir Ext IsAbs Join Match Split",
	"regexp":                       "Compile CompilePOSIX Match MatchString MustCompile MustCompilePOSIX QuoteMeta",
	"regexp.Regexp":                "Copy Expand ExpandString Find FindAll FindAllIndex FindAllString FindAllStringIndex FindAllStringSubmatch FindAllStringSubmatchIndex FindAllSubmatch FindAllSubmatchIndex FindIndex FindString FindStringIndex FindStringSubmatch FindStringSubmatchIndex FindSubmatch FindSubmatchIndex LiteralPrefix Longest Match MatchString NumSubexp ReplaceAll ReplaceAllFunc ReplaceAllLiteral ReplaceAllLiteralString ReplaceAllString ReplaceAllStringFunc Split String SubexpIndex SubexpNames",
	"slices":                       "BinarySearch BinarySearchFunc Clip Clone Compact CompactFunc Compare CompareFunc Concat Contains ContainsFunc Delete DeleteFunc Equal EqualFunc Grow Index IndexFunc Insert IsSorted IsSortedFunc Max MaxFunc Min MinFunc Repeat Replace Reverse Sort SortFunc SortStableFunc",
	"sort":                         "Find Float64s Float64sAreSorted Ints IntsAreSorted Search SearchFloat64s SearchInts SearchStrings Slice SliceIsSorted SliceStable Strings StringsAreSorted",
	"strconv":                      "AppendBool AppendFloat AppendInt AppendQuote AppendQuoteRune AppendQuoteRuneToASCII AppendQuoteRuneToGraphic AppendQuoteToASCII AppendQuoteToGraphic AppendUint Atoi CanBackquote FormatBool FormatComplex FormatFloat FormatInt FormatUint IsGraphic IsPrint Itoa ParseBool ParseComplex ParseFloat ParseInt ParseUint Quote QuoteRune QuoteRuneToASCII QuoteRuneToGraphic QuoteToASCII QuoteToGraphic QuotedPrefix Unquote UnquoteChar",
	"strings":                      "Clone Compare Contains ContainsAny ContainsFunc ContainsRune Count Cut CutPrefix CutSuffix EqualFold Fields FieldsFunc HasPrefix HasSuffix Index IndexAny IndexByte IndexFunc IndexRune Join LastIndex LastIndexAny LastIndexByte LastIndexFunc Map NewReader NewReplacer Repeat Replace ReplaceAll Split SplitAfter SplitAfterN SplitN ToLower ToTitle ToUpper ToValidUTF8 Trim TrimFunc TrimLeft TrimLeftFunc TrimPrefix TrimRight TrimRightFunc TrimSpace TrimSuffix",
	"strings.Builder":              "Cap Grow Len Reset String Write WriteByte WriteRune WriteString",
	"strings.Reader":               "Len Read ReadAt ReadByte ReadRune Reset Seek Size UnreadByte UnreadRune",
	"strings.Replacer":             "Replace",
	"unicode":                      "In Is IsControl IsDigit IsGraphic IsLetter IsLower IsMark IsNumber IsOneOf IsPrint IsPunct IsSpace IsSymbol IsTitle IsUpper SimpleFold To ToLower ToTitle ToUpper",
	"unicode/utf8":                 "AppendRune DecodeLastRune DecodeLastRuneInString DecodeRune DecodeRuneInString EncodeRune FullRune FullRuneInString RuneCount RuneCountInString RuneLen RuneStart Valid ValidRune ValidString",
	"unicode/utf16":                "AppendRune Decode DecodeRune Encode EncodeRune IsSurrogate RuneLen",
	"net/url":                      "JoinPath Parse ParseQuery ParseRequestURI PathEscape PathUnescape QueryEscape QueryUnescape User UserPassword",
	"net/url.URL":                  "EscapedFragment EscapedPath Hostname IsAbs JoinPath Parse Port Query Redacted RequestURI ResolveReference String",
	"net/url.Values":               "Add Del Encode Get Has Set",
	"encoding/ascii85":             "Decode Encode MaxEncodedLen",
	"encoding/base32":              "NewEncoding",
	"encoding/base32.Encoding":     "AppendDecode AppendEncode Decode DecodeString DecodedLen Encode EncodeToString EncodedLen WithPadding",
	"encoding/base64":              "NewEncoding",
	"encoding/base64.Encoding":     "AppendDecode AppendEncode Decode DecodeString DecodedLen Encode EncodeToString EncodedLen Strict WithPadding",
	"encoding/binary":              "AppendUvarint AppendVarint PutUvarint PutVarint Size Uvarint Varint",
	"encoding/binary.littleEndian": "PutUint16 PutUint32 PutUint64 Uint16 Uint32 Uint64 AppendUint16 AppendUint32 AppendUint64",
	"encoding/binary.bigEndian":    "PutUint16 PutUint32 PutUint64 Uint16 Uint32 Uint64 AppendUint16 AppendUint32 AppendUint64",
	"encoding/csv":                 "NewReader NewWriter",
	"encoding/csv.Reader":          "FieldPos InputOffset Read ReadAll",
	"encoding/csv.Writer":          "Error Flush Write WriteAll",
	"encoding/hex":                 "AppendDecode AppendEncode Decode DecodeString DecodedLen Dump Encode EncodeToString EncodedLen",
	"crypto/sha256":                "New New224 Sum224 Sum256",
	"crypto/sha512":                "New New384 New512_224 New512_256 Sum384 Sum512 Sum512_224 Sum512_256",
	"crypto/md5":                   "New Sum",
	"crypto/hmac":                  "Equal New",
	"crypto/subtle":                "ConstantTimeByteEq ConstantTimeCompare ConstantTimeCopy ConstantTimeEq ConstantTimeLessOrEq ConstantTimeSelect XORBytes",
}

func contains(list, name string) bool {
	return name != "" && strings.Contains(" "+list+" ", " "+name+" ")
}
func receiver(t types.Type) string {
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}
func random(path string) bool {
	return path == "math/rand" || strings.HasPrefix(path, "math/rand/") || path == "crypto/rand" || path == "hash/maphash"
}
func target(path, name string) bool {
	switch path {
	case "runtime":
		return contains("GOOS GOARCH", name)
	case "unsafe":
		return contains("Alignof Sizeof Offsetof", name)
	case "math/bits":
		return name == "UintSize"
	case "strconv":
		return name == "IntSize"
	}
	return false
}
func safeVar(path, name string) bool {
	switch path {
	case "encoding/base64":
		return contains("StdEncoding URLEncoding RawStdEncoding RawURLEncoding", name)
	case "encoding/base32":
		return contains("StdEncoding HexEncoding", name)
	case "encoding/binary":
		return contains("LittleEndian BigEndian", name)
	case "hash/crc32":
		return name == "IEEETable"
	case "unicode":
		return contains("Letter Digit Upper Lower White_Space Number", name)
	}
	return false
}

func (s *scan) classify(c *ast.CallExpr, path, recv, name string) {
	key := path
	if recv != "" {
		key += "." + recv
	}
	tag := key + "." + name
	switch {
	case target(path, name):
		s.mark(TierTargetPure, tag)
		return
	case random(path), path == "maps" && contains("Keys Values All Collect", name), path == "runtime" && contains("NumCPU GOMAXPROCS", name), path == "time" && contains("Now Since Until After Sleep NewTimer NewTicker", name), path == "testing" && name == "Parallel":
		s.mark(TierNonDet, tag)
		return
	case path == "testing" && contains("T B F common", recv) && contains("Run Error Errorf Fatal Fatalf Log Logf Helper Cleanup Name Failed Skipped Fail FailNow", name):
		if contains("Error Errorf Fatal Fatalf Log Logf", name) {
			s.format(c, strings.HasSuffix(name, "f"))
			return
		}
	case key == "fmt" && contains("Sprint Sprintln Sprintf Errorf", name):
		s.format(c, strings.HasSuffix(name, "f"))
		return
	case (key == "encoding/json" || key == "encoding/xml") && contains("Marshal MarshalIndent Unmarshal", name):
		i := 0
		if name == "Unmarshal" {
			i = 1
		}
		if len(c.Args) <= i || !s.inspectType(s.info.TypeOf(c.Args[i]), path, map[types.Type]bool{}) {
			s.mark(TierHostEffectful, tag+":custom")
		}
		return
	case key == "encoding/json" && name == "Valid":
		return
	case tag == "net/http/httptest.NewRecorder", key == "net/http/httptest.ResponseRecorder" && contains("Write WriteHeader WriteString Flush", name), key == "testing/fstest.MapFS" && contains("Open ReadFile ReadDir Stat Glob Sub", name):
		s.mark(TierSandboxed, tag)
		return
	case key == "testing/iotest" && contains("DataErrReader HalfReader OneByteReader TestReader TimeoutReader TruncateWriter", name), key == "encoding/csv" && contains("NewReader NewWriter", name):
		if len(c.Args) == 0 || !memory(s.info.TypeOf(c.Args[0])) {
			s.mark(TierHostEffectful, tag+":stream")
		} else if path == "testing/iotest" {
			s.mark(TierSandboxed, tag)
		}
		return
	case contains(pure[key], name):
	default:
		s.mark(TierHostEffectful, tag)
		return
	}
	for _, arg := range c.Args {
		// A single multi-valued expression supplies separate arguments.
		// No callback returned this way has a directly provable body.
		if tuple, ok := s.info.TypeOf(arg).(*types.Tuple); ok {
			sig := s.info.TypeOf(c.Fun).Underlying().(*types.Signature)
			if hasCallback(sig.Params()) || hasCallback(tuple) {
				s.mark(TierHostEffectful, tag+":callback")
			}
		} else if _, ok := s.info.TypeOf(arg).Underlying().(*types.Signature); ok && !s.callback(arg) {
			s.mark(TierHostEffectful, tag+":callback")
		}
	}
}

func hasCallback(tuple *types.Tuple) bool {
	for i := 0; i < tuple.Len(); i++ {
		if _, ok := tuple.At(i).Type().Underlying().(*types.Signature); ok {
			return true
		}
	}
	return false
}

func memory(t types.Type) bool {
	switch types.TypeString(t, nil) {
	case "*bytes.Buffer", "*bytes.Reader", "*strings.Reader", "*strings.Builder":
		return true
	}
	return false
}
func (s *scan) callback(e ast.Expr) bool {
	if _, ok := ast.Unparen(e).(*ast.FuncLit); ok {
		return true
	}
	f, ok := s.targetObject(e).(*types.Func)
	if !ok || f.Pkg() == nil {
		return false
	}
	if d := s.funcs[f.Origin()]; d != nil {
		s.visit(d)
		return true
	}
	return f.Signature().Recv() == nil && contains(pure[f.Pkg().Path()], f.Name())
}

func (s *scan) format(c *ast.CallExpr, formatted bool) {
	args := c.Args
	if formatted {
		if len(args) == 0 {
			return
		}
		v := s.info.Types[args[0]].Value
		if v == nil || v.Kind() != constant.String || pointerVerb(constant.StringVal(v)) {
			s.mark(TierHostEffectful, "format:unproven-or-pointer")
		}
		args = args[1:]
	}
	for _, arg := range args {
		if !s.inspectType(s.info.TypeOf(arg), "fmt", map[types.Type]bool{}) {
			s.mark(TierHostEffectful, "format:unproven-type")
		}
	}
}

func pointerVerb(format string) bool {
	for {
		_, tail, ok := strings.Cut(format, "%")
		if !ok {
			return false
		}
		tail = strings.TrimLeft(tail, "#0+- .*[]123456789")
		if tail == "" {
			return false
		}
		if tail[0] == 'p' {
			return true
		}
		format = tail[1:]
	}
}

// Formatting and codecs may dispatch methods even on nested fields. Check
// both method sets because the codec may take an address before dispatch.
func (s *scan) inspectType(t types.Type, mode string, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	if seen[t] {
		return true
	}
	seen[t] = true
	if types.IsInterface(t) {
		return false
	}
	names := "String GoString Format Error"
	if mode != "fmt" {
		names = "MarshalText UnmarshalText AppendText MarshalJSON UnmarshalJSON MarshalXML UnmarshalXML MarshalXMLAttr UnmarshalXMLAttr"
		if mode == "encoding/json" {
			names += " IsZero MarshalJSONTo UnmarshalJSONFrom"
		}
	}
	for _, name := range strings.Fields(names) {
		obj, _, _ := types.LookupFieldOrMethod(t, true, nil, name)
		if f, ok := obj.(*types.Func); ok {
			d := s.funcs[f.Origin()]
			if d == nil {
				return false
			}
			s.visit(d)
		}
	}
	switch x := t.Underlying().(type) {
	case *types.Basic:
		return x.Kind() != types.UnsafePointer
	case *types.Pointer:
		return mode != "fmt" && s.inspectType(x.Elem(), mode, seen)
	case *types.Slice:
		return s.inspectType(x.Elem(), mode, seen)
	case *types.Array:
		return s.inspectType(x.Elem(), mode, seen)
	case *types.Struct:
		for i := 0; i < x.NumFields(); i++ {
			if !s.inspectType(x.Field(i).Type(), mode, seen) {
				return false
			}
		}
		return true
	}
	return false
}

// These grants apply only to direct calls. In particular, callback and
// function-value checks must never consult this table.
var directOnly = map[string]string{
	"time":               "ParseDuration",
	"time.Duration":      "Hours Minutes Seconds Milliseconds Microseconds Nanoseconds Round Truncate Abs String",
	"time.Time":          "Add Sub Before After Equal Compare Unix UnixMilli UnixMicro UnixNano UTC IsZero Round Truncate Format String",
	"net/netip":          "ParseAddr MustParseAddr AddrFrom4 AddrFrom16 AddrFromSlice ParsePrefix MustParsePrefix PrefixFrom ParseAddrPort MustParseAddrPort AddrPortFrom",
	"net/netip.Addr":     "IsValid Is4 Is6 Is4In6 IsLoopback IsPrivate IsGlobalUnicast IsMulticast IsUnspecified IsLinkLocalUnicast IsLinkLocalMulticast IsInterfaceLocalMulticast BitLen Zone WithZone Unmap As4 As16 AsSlice Next Prev Compare Less String AppendTo Prefix",
	"net/netip.Prefix":   "IsValid Addr Bits Masked Contains Overlaps IsSingleIP Compare String AppendTo",
	"net/netip.AddrPort": "IsValid Addr Port Compare String AppendTo",
	"context":            "Background TODO",
}

// audited handles only v2 candidates. Other calls retain their previous
// classification (including nondeterministic timers and map iterators).
func (s *scan) audited(c *ast.CallExpr, fn *types.Func, recv string) bool {
	key := fn.Pkg().Path()
	if recv != "" {
		key += "." + recv
	}
	name := fn.Name()
	tag := key + "." + name
	if !contains(directOnly[key], name) {
		switch tag {
		case "time.Date", "time.Unix", "time.UnixMilli", "time.UnixMicro",
			"errors.Is", "errors.As", "errors.Unwrap", "errors.Join",
			"context.WithValue", "maps.Clone", "maps.Copy", "maps.Equal":
		default:
			return false
		}
	}
	if !s.provenCall(c, fn, tag) {
		s.mark(TierHostEffectful, tag)
	}
	return true
}

func (s *scan) provenCall(c *ast.CallExpr, fn *types.Func, tag string) bool {
	if c.Ellipsis.IsValid() {
		return false
	}
	for _, arg := range c.Args {
		if !concreteArg(s.info.TypeOf(arg), map[types.Type]bool{}) {
			return false
		}
	}
	if r := fn.Signature().Recv(); r != nil {
		sel, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		m := s.info.Selections[sel]
		if m == nil || m.Kind() != types.MethodVal || m.Obj() != fn || !types.Identical(types.Unalias(m.Recv()), types.Unalias(r.Type())) {
			return false
		}
		// The visitor encounters this outer call before its receiver.
		if tag == "time.Time.UTC" {
			if inner, ok := ast.Unparen(sel.X).(*ast.CallExpr); ok {
				if s.utcUnix == nil {
					s.utcUnix = map[*ast.CallExpr]bool{}
				}
				s.utcUnix[inner] = true
			}
		}
		return true
	}
	if !packageObject(fn, fn.Pkg().Path(), fn.Name()) {
		return false
	}
	switch tag {
	case "time.Date":
		return len(c.Args) == 8 && s.utcArgs[plainIdent(c.Args[7])]
	case "time.Unix", "time.UnixMilli", "time.UnixMicro":
		return s.utcUnix[c]
	case "context.WithValue":
		return len(c.Args) == 3 && strictComparable(s.info.TypeOf(c.Args[1]))
	case "errors.Is", "errors.As", "errors.Join", "errors.Unwrap":
		if !s.hooksChecked {
			s.hooksChecked = true
			for _, d := range s.hooks {
				s.visit(d)
			}
		}
		return !s.unprovenHook && (tag != "errors.As" || len(c.Args) == 2 && s.freshTarget(c.Args[1]))
	case "maps.Clone":
		v, ok := s.cloneLocal[c]
		return ok && !s.escapes[v] && !s.changed[v]
	case "maps.Copy":
		if len(c.Args) != 2 || !s.localDestination(c.Args[0]) {
			return false
		}
		dst := s.localVar(c.Args[0])
		m, ok := s.info.TypeOf(c.Args[0]).Underlying().(*types.Map)
		return ok && (dst == nil || dst != s.localVar(c.Args[1])) && reflexiveKey(m.Key())
	case "maps.Equal":
		for _, arg := range c.Args {
			m, ok := s.info.TypeOf(arg).Underlying().(*types.Map)
			if !ok || !strictComparable(m.Key()) || !strictComparable(m.Elem()) {
				return false
			}
		}
	}
	return true
}

// A type parameter can also hide behind a pointer or in a map whose
// underlying key and value types are otherwise comparable.
func concreteArg(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if seen[t] {
		return true
	}
	seen[t] = true
	switch x := t.(type) {
	case *types.Tuple, *types.TypeParam:
		return false
	case *types.Named:
		for arg := range x.TypeArgs().Types() {
			if !concreteArg(arg, seen) {
				return false
			}
		}
		if x.Obj().Pkg() != nil && x.Obj().Parent() != x.Obj().Pkg().Scope() {
			return concreteArg(x.Underlying(), seen)
		}
	case *types.Array:
		return concreteArg(x.Elem(), seen)
	case *types.Slice:
		return concreteArg(x.Elem(), seen)
	case *types.Pointer:
		return concreteArg(x.Elem(), seen)
	case *types.Map:
		return concreteArg(x.Key(), seen) && concreteArg(x.Elem(), seen)
	case *types.Struct:
		for f := range x.Fields() {
			if !concreteArg(f.Type(), seen) {
				return false
			}
		}
	}
	return true
}

// Copying a NaN key inserts a new entry even when the key came from
// the destination. Iteration may then visit the new entry as well.
// Interfaces (including type parameter constraints) can hide such keys.
func reflexiveKey(t types.Type) bool {
	switch x := t.Underlying().(type) {
	case *types.Basic:
		return x.Info()&(types.IsFloat|types.IsComplex) == 0
	case *types.Pointer, *types.Chan:
		return true
	case *types.Array:
		return reflexiveKey(x.Elem())
	case *types.Struct:
		for f := range x.Fields() {
			if !reflexiveKey(f.Type()) {
				return false
			}
		}
		return true
	}
	return false
}

func strictComparable(t types.Type) bool {
	t = types.Unalias(t)
	if _, ok := t.(*types.TypeParam); ok || !types.Comparable(t) {
		return false
	}
	switch x := t.Underlying().(type) {
	case *types.Basic:
		return x.Kind() != types.UntypedNil && x.Kind() != types.UnsafePointer
	case *types.Array:
		return strictComparable(x.Elem())
	case *types.Struct:
		for f := range x.Fields() {
			if !strictComparable(f.Type()) {
				return false
			}
		}
		return true
	case *types.Pointer:
		_, generic := types.Unalias(x.Elem()).(*types.TypeParam)
		return !generic
	}
	return false
}

func (s *scan) builtinCall(e ast.Expr, name string) bool {
	c, ok := ast.Unparen(e).(*ast.CallExpr)
	return ok && s.targetObject(c.Fun) == types.Universe.Lookup(name)
}

func (a *Analyzer) localVar(e ast.Expr) *types.Var {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok {
		return nil
	}
	v, ok := a.info.Uses[id].(*types.Var)
	if !ok || v.Kind() != types.LocalVar {
		return nil
	}
	return v
}

func (s *scan) freshTarget(e ast.Expr) bool {
	if u, ok := ast.Unparen(e).(*ast.UnaryExpr); ok && u.Op == token.AND {
		return s.localVar(u.X) != nil
	}
	if v := s.localVar(e); v != nil && !s.changed[v] {
		e = s.initial[v]
	}
	return e != nil && s.builtinCall(e, "new")
}

func (s *scan) localDestination(e ast.Expr) bool {
	if v := s.localVar(e); v != nil {
		if s.escapes[v] || s.changed[v] || s.initial[v] == nil {
			return false
		}
		e = s.initial[v]
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.CompositeLit:
		return true
	case *ast.CallExpr:
		return s.builtinCall(x, "make") || s.cloneLocal[x] != nil
	}
	return false
}
