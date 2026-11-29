package types

import (
	"encoding/json"
	"fmt"
	"strings"
)

// UnmarshalJSON accepts a millisecond integer. null and "" become 0 so a
// payload can omit a time that has not happened yet (for example published_at
// on a listing that has not been stamped).
func (t *TS) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" || s == `""` {
		*t = 0
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return fmt.Errorf("timestamp: %w", err)
	}
	*t = TS(n)
	return nil
}
