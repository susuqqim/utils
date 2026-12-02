package auth

import "testing"

// TestNormalizeExpiresAt 归一化到期时间戳：未知保持 0（不伪造）、秒原样、毫秒降为秒。
// 回退即变红的口径：<=0 若被补成某个"未来时间"，unknown 用例红；毫秒若不除 1000，
// 时间戳落到 5 万年后（面板有效期显示异常）；1e11 边界两侧若判反，边界用例红。
func TestNormalizeExpiresAt(t *testing.T) {
	cases := []struct {
		name string
		in   int64
		want int64
	}{
		{"zero_is_unknown", 0, 0},
		{"negative_is_unknown", -1, 0},
		{"unix_seconds_unchanged", 1790000000, 1790000000},
		{"unix_millis_to_seconds", 1790000000123, 1790000000},
		// 1e11 秒 ≈ 5138 年：仍是合法秒值，原样返回（阈值是 >，不是 >=）。
		{"boundary_1e11_kept_as_seconds", 100_000_000_000, 100_000_000_000},
		// 1e11+1 已越界 → 按毫秒处理，整数除法截断。
		{"boundary_1e11_plus_1_is_millis", 100_000_000_001, 100_000_000},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := NormalizeExpiresAt(c.in); got != c.want {
				t.Fatalf("NormalizeExpiresAt(%d) = %d, want %d", c.in, got, c.want)
			}
		})
	}
}

// TestExpiresAtValueLocksAndReads 访问器读到的值必须与字段一致（pool 靠它透出 AccessExpires），
// 且 <=0 语义透传（未知到期时间 = 0，不能被"修正"成某个时间）。
func TestExpiresAtValueLocksAndReads(t *testing.T) {
	a := &Auth{ExpiresAt: 1790000000}
	if got := a.ExpiresAtValue(); got != 1790000000 {
		t.Fatalf("ExpiresAtValue() = %d, want 1790000000", got)
	}
	var nilAuth *Auth
	if got := nilAuth.ExpiresAtValue(); got != 0 {
		t.Fatalf("nil ExpiresAtValue() = %d, want 0", got)
	}
	zero := &Auth{}
	if got := zero.ExpiresAtValue(); got != 0 {
		t.Fatalf("unknown ExpiresAtValue() = %d, want 0", got)
	}
}
