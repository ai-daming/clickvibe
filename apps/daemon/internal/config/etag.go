package config

// IsStrongRepoETag reports whether s is a single strong HTTP entity tag.
// The syntax is byte-oriented and permits obs-text (0x80-0xff).
func IsStrongRepoETag(s string) bool {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return false
	}
	for i := 1; i < len(s)-1; i++ {
		if b := s[i]; b <= ' ' || b == '"' || b == 0x7f {
			return false
		}
	}
	return true
}
