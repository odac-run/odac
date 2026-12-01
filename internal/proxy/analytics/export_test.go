package analytics

// Process runs one record through the aggregator synchronously, for the external
// pipeline tests and benchmarks.
func Process(a *Aggregator, r *Record) { a.process(r) }
