package jit

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// opNames names the accepted opcodes, for listings and failure messages.
var opNames = map[byte]string{
	opUnreachable: "unreachable", opNop: "nop", opBlock: "block", opLoop: "loop", opIf: "if", opElse: "else",
	opEnd: "end", opBr: "br", opBrIf: "br_if", opBrTable: "br_table", opReturn: "return", opDrop: "drop",
	opSelect: "select", opLocalGet: "local.get", opLocalSet: "local.set", opLocalTee: "local.tee",
	opI32Load: "i32.load", opI64Load: "i64.load", opI32Load8S: "i32.load8_s", opI32Load8U: "i32.load8_u",
	opI32Load16S: "i32.load16_s", opI32Load16U: "i32.load16_u", opI64Load8S: "i64.load8_s",
	opI64Load8U: "i64.load8_u", opI64Load16S: "i64.load16_s", opI64Load16U: "i64.load16_u",
	opI64Load32S: "i64.load32_s", opI64Load32U: "i64.load32_u", opI32Store: "i32.store",
	opI64Store: "i64.store", opI32Store8: "i32.store8", opI32Store16: "i32.store16",
	opI64Store8: "i64.store8", opI64Store16: "i64.store16", opI64Store32: "i64.store32",
	opI32Const: "i32.const", opI64Const: "i64.const",
	opI32Eqz: "i32.eqz", opI32Eq: "i32.eq", opI32Ne: "i32.ne", opI32LtS: "i32.lt_s", opI32LtU: "i32.lt_u",
	opI32GtS: "i32.gt_s", opI32GtU: "i32.gt_u", opI32LeS: "i32.le_s", opI32LeU: "i32.le_u",
	opI32GeS: "i32.ge_s", opI32GeU: "i32.ge_u",
	opI64Eqz: "i64.eqz", opI64Eq: "i64.eq", opI64Ne: "i64.ne", opI64LtS: "i64.lt_s", opI64LtU: "i64.lt_u",
	opI64GtS: "i64.gt_s", opI64GtU: "i64.gt_u", opI64LeS: "i64.le_s", opI64LeU: "i64.le_u",
	opI64GeS: "i64.ge_s", opI64GeU: "i64.ge_u",
	opI32Clz: "i32.clz", opI32Ctz: "i32.ctz", opI32Popcnt: "i32.popcnt", opI32Add: "i32.add",
	opI32Sub: "i32.sub", opI32Mul: "i32.mul", opI32DivS: "i32.div_s", opI32DivU: "i32.div_u",
	opI32RemS: "i32.rem_s", opI32RemU: "i32.rem_u", opI32And: "i32.and", opI32Or: "i32.or",
	opI32Xor: "i32.xor", opI32Shl: "i32.shl", opI32ShrS: "i32.shr_s", opI32ShrU: "i32.shr_u",
	opI32Rotl: "i32.rotl", opI32Rotr: "i32.rotr",
	opI64Clz: "i64.clz", opI64Ctz: "i64.ctz", opI64Popcnt: "i64.popcnt", opI64Add: "i64.add",
	opI64Sub: "i64.sub", opI64Mul: "i64.mul", opI64DivS: "i64.div_s", opI64DivU: "i64.div_u",
	opI64RemS: "i64.rem_s", opI64RemU: "i64.rem_u", opI64And: "i64.and", opI64Or: "i64.or",
	opI64Xor: "i64.xor", opI64Shl: "i64.shl", opI64ShrS: "i64.shr_s", opI64ShrU: "i64.shr_u",
	opI64Rotl: "i64.rotl", opI64Rotr: "i64.rotr",
	opI32WrapI64: "i32.wrap_i64", opI64ExtendI32S: "i64.extend_i32_s", opI64ExtendI32U: "i64.extend_i32_u",
	opI32Extend8S: "i32.extend8_s", opI32Extend16S: "i32.extend16_s", opI64Extend8S: "i64.extend8_s",
	opI64Extend16S: "i64.extend16_s", opI64Extend32S: "i64.extend32_s",
}

// listing is a function's body as text, one instruction a line,
// indented by nesting.
func listing(f *Func) string {
	var b strings.Builder
	depth := 1
	for i, in := range f.Code {
		if in.Op == opEnd || in.Op == opElse {
			depth--
		}
		fmt.Fprintf(&b, "%5d %s%s", i, strings.Repeat("  ", depth), opNames[in.Op])
		switch in.Op {
		case opBlock, opLoop, opIf:
			if t := ValType(in.Imm); t != noType {
				fmt.Fprintf(&b, " (result %v)", t)
			}
			depth++
		case opElse:
			depth++
		case opBr, opBrIf, opLocalGet, opLocalSet, opLocalTee:
			fmt.Fprintf(&b, " %d", in.Imm)
		case opI32Const:
			fmt.Fprintf(&b, " %d", int32(in.Imm))
		case opI64Const:
			fmt.Fprintf(&b, " %d", int64(in.Imm))
		case opBrTable:
			fmt.Fprintf(&b, " %v", in.Table)
		default:
			if _, _, _, ok := memAccess(in.Op); ok {
				fmt.Fprintf(&b, " offset=%d", in.Imm)
			}
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// TestListModule prints the listing of the module file GOLINUX_JIT_LIST
// names, to read what kwemu emits.
func TestListModule(t *testing.T) {
	path := os.Getenv("GOLINUX_JIT_LIST")
	if path == "" {
		t.Skip("GOLINUX_JIT_LIST is not set")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(b, 1<<40)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("locals %d, operand stack %d\n%s", len(f.Locals), f.MaxHeight, listing(f))
	if out := os.Getenv("GOLINUX_JIT_ASM"); out != "" {
		// The machine code as an assembler source of .inst words, to
		// disassemble (clang -c, objdump -d).
		p, err := Compile(f, 1<<30)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		b.WriteString(".text\n.globl _f\n_f:\n")
		for _, w := range p.Code {
			fmt.Fprintf(&b, ".inst 0x%08x\n", w)
		}
		if err := os.WriteFile(out, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
