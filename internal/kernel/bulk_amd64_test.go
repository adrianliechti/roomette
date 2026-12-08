package kernel

// bulkModes are the routines to time: x86-64 has one.
var bulkModes = []bulkMode{{"", func() func() { return func() {} }}}
