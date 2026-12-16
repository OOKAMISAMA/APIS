package buildinfo

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Release channel identifiers exposed in buildinfo.Info.Channel.
const (
	ChannelStable     = "stable"
	ChannelPrerelease = "prerelease"
	ChannelDev        = "dev"
)

// ErrInvalidSemVer is returned when a version string is not valid SemVer 2.0.0.
var ErrInvalidSemVer = errors.New("buildinfo: invalid semantic version")

// SemVer represents a parsed Semantic Versioning 2.0.0 version.
type SemVer struct {
	Major      int
	Minor      int
	Patch      int
	Prerelease []string
	Build      string
}

// String formats SemVer in canonical form without a leading "v".
func (v SemVer) String() string {
	var b strings.Builder
	b.WriteString(strconv.Itoa(v.Major))
	b.WriteByte('.')
	b.WriteString(strconv.Itoa(v.Minor))
	b.WriteByte('.')
	b.WriteString(strconv.Itoa(v.Patch))
	if len(v.Prerelease) > 0 {
		b.WriteByte('-')
		b.WriteString(strings.Join(v.Prerelease, "."))
	}
	if v.Build != "" {
		b.WriteByte('+')
		b.WriteString(v.Build)
	}
	return b.String()
}

// NormalizeVersion trims whitespace and strips an optional leading "v"/"V"
// prefix when immediately followed by an ASCII digit (e.g. "v1.2.0" -> "1.2.0").
func NormalizeVersion(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 && (s[0] == 'v' || s[0] == 'V') && s[1] >= '0' && s[1] <= '9' {
		return s[1:]
	}
	return s
}

// ResolveVersion picks the primary version if it is non-empty and not "dev",
// otherwise falls back to fallback if non-empty and not "dev", otherwise "dev".
func ResolveVersion(primary, fallback string) string {
	if p := NormalizeVersion(primary); p != "" && !strings.EqualFold(p, ChannelDev) {
		return p
	}
	if f := NormalizeVersion(fallback); f != "" && !strings.EqualFold(f, ChannelDev) {
		return f
	}
	return ChannelDev
}

// ParseSemVer parses a SemVer 2.0.0 version string (allowing an optional
// leading "v" or "V" prefix). Strings such as "", "dev", or malformed versions
// return ErrInvalidSemVer.
func ParseSemVer(raw string) (SemVer, error) {
	s := NormalizeVersion(raw)
	if s == "" || strings.EqualFold(s, ChannelDev) {
		return SemVer{}, fmt.Errorf("%w: %q", ErrInvalidSemVer, raw)
	}

	var buildMeta string
	if plusIdx := strings.IndexByte(s, '+'); plusIdx >= 0 {
		buildMeta = s[plusIdx+1:]
		s = s[:plusIdx]
		if !isValidBuildMetadata(buildMeta) {
			return SemVer{}, fmt.Errorf("%w: invalid build metadata in %q", ErrInvalidSemVer, raw)
		}
	}

	var preParts []string
	if dashIdx := strings.IndexByte(s, '-'); dashIdx >= 0 {
		preRaw := s[dashIdx+1:]
		s = s[:dashIdx]
		if preRaw == "" {
			return SemVer{}, fmt.Errorf("%w: empty prerelease in %q", ErrInvalidSemVer, raw)
		}
		preParts = strings.Split(preRaw, ".")
		for _, part := range preParts {
			if !isValidPrereleaseIdent(part) {
				return SemVer{}, fmt.Errorf("%w: invalid prerelease identifier %q in %q", ErrInvalidSemVer, part, raw)
			}
		}
	}

	core := strings.Split(s, ".")
	if len(core) != 3 {
		return SemVer{}, fmt.Errorf("%w: expected MAJOR.MINOR.PATCH in %q", ErrInvalidSemVer, raw)
	}

	major, err := parseSemVerNumericCore(core[0])
	if err != nil {
		return SemVer{}, fmt.Errorf("%w: invalid major in %q", ErrInvalidSemVer, raw)
	}
	minor, err := parseSemVerNumericCore(core[1])
	if err != nil {
		return SemVer{}, fmt.Errorf("%w: invalid minor in %q", ErrInvalidSemVer, raw)
	}
	patch, err := parseSemVerNumericCore(core[2])
	if err != nil {
		return SemVer{}, fmt.Errorf("%w: invalid patch in %q", ErrInvalidSemVer, raw)
	}

	return SemVer{
		Major:      major,
		Minor:      minor,
		Patch:      patch,
		Prerelease: preParts,
		Build:      buildMeta,
	}, nil
}

// CompareSemVer compares two parsed SemVer values per SemVer 2.0.0 §11.
// Build metadata is ignored in precedence comparisons.
// Returns -1 if a < b, 0 if a == b, and +1 if a > b.
func CompareSemVer(a, b SemVer) int {
	if a.Major != b.Major {
		return cmpInt(a.Major, b.Major)
	}
	if a.Minor != b.Minor {
		return cmpInt(a.Minor, b.Minor)
	}
	if a.Patch != b.Patch {
		return cmpInt(a.Patch, b.Patch)
	}

	// Normal release has higher precedence than any prerelease.
	if len(a.Prerelease) == 0 && len(b.Prerelease) == 0 {
		return 0
	}
	if len(a.Prerelease) == 0 {
		return 1
	}
	if len(b.Prerelease) == 0 {
		return -1
	}

	n := len(a.Prerelease)
	if len(b.Prerelease) < n {
		n = len(b.Prerelease)
	}
	for i := 0; i < n; i++ {
		if c := comparePrereleaseIdent(a.Prerelease[i], b.Prerelease[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(a.Prerelease), len(b.Prerelease))
}

// CompareVersions parses and compares two SemVer strings.
// Returns an error wrapping ErrInvalidSemVer if either string is not valid SemVer.
func CompareVersions(a, b string) (int, error) {
	va, err := ParseSemVer(a)
	if err != nil {
		return 0, err
	}
	vb, err := ParseSemVer(b)
	if err != nil {
		return 0, err
	}
	return CompareSemVer(va, vb), nil
}

// IsDowngrade reports whether targetVersion has lower SemVer precedence than
// currentVersion. Returns an error if either version is not valid SemVer.
func IsDowngrade(currentVersion, targetVersion string) (bool, error) {
	cmp, err := CompareVersions(targetVersion, currentVersion)
	if err != nil {
		return false, err
	}
	return cmp < 0, nil
}

// IsDevVersion reports whether raw is empty, "dev", or not a valid SemVer string.
func IsDevVersion(raw string) bool {
	_, err := ParseSemVer(raw)
	return err != nil
}

// ChannelForVersion classifies a version string into "stable", "prerelease", or "dev".
func ChannelForVersion(raw string) string {
	sv, err := ParseSemVer(raw)
	if err != nil {
		return ChannelDev
	}
	if len(sv.Prerelease) > 0 {
		return ChannelPrerelease
	}
	return ChannelStable
}

func parseSemVerNumericCore(s string) (int, error) {
	if s == "" {
		return 0, ErrInvalidSemVer
	}
	if len(s) > 1 && s[0] == '0' {
		return 0, ErrInvalidSemVer
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, ErrInvalidSemVer
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, ErrInvalidSemVer
	}
	return n, nil
}

func isValidPrereleaseIdent(s string) bool {
	if s == "" {
		return false
	}
	allDigits := true
	for i := 0; i < len(s); i++ {
		ch := s[i]
		isDigit := ch >= '0' && ch <= '9'
		isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
		if !isDigit && !isAlpha && ch != '-' {
			return false
		}
		if !isDigit {
			allDigits = false
		}
	}
	// Numeric prerelease identifiers must not include leading zeroes.
	if allDigits && len(s) > 1 && s[0] == '0' {
		return false
	}
	return true
}

func isValidBuildMetadata(s string) bool {
	if s == "" {
		return false
	}
	parts := strings.Split(s, ".")
	for _, part := range parts {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			ch := part[i]
			isDigit := ch >= '0' && ch <= '9'
			isAlpha := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')
			if !isDigit && !isAlpha && ch != '-' {
				return false
			}
		}
	}
	return true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func comparePrereleaseIdent(a, b string) int {
	aNum := isAllDigits(a)
	bNum := isAllDigits(b)
	switch {
	case aNum && bNum:
		// Compare arbitrary-length canonical decimal strings without overflow.
		if len(a) != len(b) {
			return cmpInt(len(a), len(b))
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	case aNum && !bNum:
		return -1
	case !aNum && bNum:
		return 1
	default:
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	}
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
