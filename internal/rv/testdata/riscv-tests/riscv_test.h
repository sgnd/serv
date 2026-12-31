// The environment of the official RISC-V instruction tests
// (github.com/riscv-software-src/riscv-tests) for the machine of serv, in
// place of env/p of the tests. That one needs the privileged mode of a real
// processor, which this machine does not have; the tests themselves are used
// as they are. scripts/riscv-tests.sh builds them, and official_test.go runs
// them.
//
// A test ends with an environment call: a0 is 0 when it passed, else 1, and
// gp (TESTNUM) is 1 when it passed, else the number of the case that failed.
// SERV_EXIT is the number of that call: 0 for the bare machine, and 93, exit
// of Linux, in Linux mode.

#ifndef SERV_RISCV_TEST_H
#define SERV_RISCV_TEST_H

#ifndef SERV_EXIT
#error "SERV_EXIT is the number of the call that ends a program"
#endif

// The machine starts in the only mode it has, with floating point turned on
// where it has any.
#define RVTEST_RV64U
#define RVTEST_RV64UF

#define TESTNUM gp

#define RVTEST_CODE_BEGIN                                               \
        .section .text.init;                                            \
        .align 6;                                                       \
        .globl _start;                                                  \
_start:

#define RVTEST_CODE_END                                                 \
        unimp

#define RVTEST_PASS                                                     \
        li TESTNUM, 1;                                                  \
        li a7, SERV_EXIT;                                               \
        li a0, 0;                                                       \
        ecall

#define RVTEST_FAIL                                                     \
        li a7, SERV_EXIT;                                               \
        li a0, 1;                                                       \
        ecall

#define RVTEST_DATA_BEGIN .align 4;
#define RVTEST_DATA_END .align 4;

#endif
