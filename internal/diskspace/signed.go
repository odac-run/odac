package diskspace

import "math"

// Signed converts a size for callers that count in int64. Mounted cloud storage
// may claim more than fits, which must stay a lot instead of turning negative.
func Signed(n uint64) int64 { return int64(min(n, math.MaxInt64)) }
