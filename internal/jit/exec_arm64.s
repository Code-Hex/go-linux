//go:build (darwin || linux) && arm64

#include "textflag.h"

// The compiled code keeps to R0-R17, R19-R26 and returns with RET to
// R30; R28 (g), R29 (frame pointer), R18 and R27 are never touched, and
// it uses no stack. Go assembly functions may clobber every other
// general register.
//
// Every register the code may read but the five it is given is zeroed
// first, so that nothing Go left in them reaches the code (verify.go
// proves the code uses no other host value as a value). The entry is
// called through R27, which the code never reads.
#define ZEROREGS \
	MOVD	ZR, R0; MOVD ZR, R1; MOVD ZR, R2; MOVD ZR, R3; \
	MOVD	ZR, R4; MOVD ZR, R5; MOVD ZR, R6; MOVD ZR, R7; \
	MOVD	ZR, R8; MOVD ZR, R9; MOVD ZR, R10; MOVD ZR, R11; MOVD ZR, R12; \
	MOVD	ZR, R13; MOVD ZR, R14; MOVD ZR, R15; MOVD ZR, R16; \
	MOVD	ZR, R17; MOVD ZR, R23; MOVD ZR, R24; MOVD ZR, R25; \
	MOVD	ZR, R26

// func enter(entry uintptr, frame *Frame, mem unsafe.Pointer, limit uint64, budget int64) (r0, r1 uint64)
TEXT ·enter(SB), NOSPLIT, $16-56
	MOVD	entry+0(FP), R27
	MOVD	frame+8(FP), R21
	MOVD	mem+16(FP), R19
	MOVD	limit+24(FP), R20
	MOVD	budget+32(FP), R22
	ZEROREGS
	CALL	(R27)
	MOVD	R0, r0+40(FP)
	MOVD	R1, r1+48(FP)
	RET

// func enterSync(entry uintptr, frame *Frame, mem unsafe.Pointer, limit uint64, budget int64) (r0, r1 uint64)
//
// enter with an instruction barrier first: for code at an address that
// held other code before (map_unix_arm64.go), which this CPU may have
// fetched.
TEXT ·enterSync(SB), NOSPLIT, $16-56
	MOVD	entry+0(FP), R27
	MOVD	frame+8(FP), R21
	MOVD	mem+16(FP), R19
	MOVD	limit+24(FP), R20
	MOVD	budget+32(FP), R22
	ZEROREGS
	ISB	$15
	CALL	(R27)
	MOVD	R0, r0+40(FP)
	MOVD	R1, r1+48(FP)
	RET

// func syncCode(start, end, dline, iline uintptr)
TEXT ·syncCode(SB), NOSPLIT, $0-32
	MOVD	start+0(FP), R0
	MOVD	end+8(FP), R1
	MOVD	dline+16(FP), R2
	MOVD	iline+24(FP), R3
	SUB	$1, R2, R4
	BIC	R4, R0, R5
dloop:
	WORD	$0xd50b7b25 // DC CVAU, X5
	ADD	R2, R5, R5
	CMP	R1, R5
	BLO	dloop
	WORD	$0xd5033b9f // DSB ISH
	SUB	$1, R3, R4
	BIC	R4, R0, R5
iloop:
	WORD	$0xd50b7525 // IC IVAU, X5
	ADD	R3, R5, R5
	CMP	R1, R5
	BLO	iloop
	WORD	$0xd5033b9f // DSB ISH
	WORD	$0xd5033fdf // ISB
	RET
