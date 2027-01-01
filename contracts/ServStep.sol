// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

/// The judge of one step of serv's machine (internal/rv in Go).
///
/// It is given the state of a machine without its memory, and proofs of the
/// few leaves of memory the next step touches. It takes that one step and
/// returns the hash of the machine before and after. Two nodes that disagree
/// about a long run narrow their disagreement down to one step; this contract
/// then shows which of them is wrong, on the chain, with no one to trust.
///
/// This file and internal/rv/rv.go are the same machine written twice. A
/// difference between them is a bug in one of them.
contract ServStep {
    uint256 internal constant STATE = 320; // pc, 32 registers, cycles, halt, exit (8 bytes each), memory root
    uint256 internal constant DEPTH = 27; // 4 GiB of memory in leaves of 32 bytes
    uint256 internal constant RECORD = 32 * (1 + DEPTH); // a leaf and its siblings
    uint64 internal constant MEMORY = 1 << 32;

    uint64 internal constant RUNNING = 0;
    uint64 internal constant EXITED = 1;
    uint64 internal constant FAULT_INSTR = 2;
    uint64 internal constant FAULT_MEMORY = 3;
    uint64 internal constant FAULT_PC = 4;
    uint64 internal constant FAULT_CALL = 5;

    struct Machine {
        uint64 pc;
        uint64[32] x;
        uint64 cycles;
        uint64 halt;
        uint64 exit;
        bytes32 root;
        uint256 records; // proof records the step used; not part of the state
    }

    /// One decoded instruction and what it does.
    struct Decoded {
        uint32 opcode;
        uint32 rd;
        uint32 f3;
        uint32 f7;
        uint64 rs1;
        uint64 rs2;
        uint64 immI;
        uint64 next;
        uint64 result;
        bool writes;
    }

    error BadState();
    error BadProof();

    /// Takes one step. `state` is the machine as Machine.State gives it in Go,
    /// `proof` the leaves the step touches as Machine.Witness gives them.
    function step(bytes calldata state, bytes calldata proof) external pure returns (bytes32 before, bytes32 next) {
        if (state.length != STATE) revert BadState();
        before = sha256(state);
        Machine memory m = _decode(state);
        // Only states a machine can be in: x0 is zero and the halt code is known.
        if (m.x[0] != 0 || m.halt > FAULT_CALL) revert BadState();
        _step(m, proof);
        if (proof.length != m.records * RECORD) revert BadProof(); // nothing missing, nothing extra
        next = sha256(_encode(m));
    }

    function _decode(bytes calldata state) private pure returns (Machine memory m) {
        m.pc = _word(state, 0);
        for (uint256 i = 0; i < 32; i++) {
            m.x[i] = _word(state, 8 + 8 * i);
        }
        m.cycles = _word(state, 264);
        m.halt = _word(state, 272);
        m.exit = _word(state, 280);
        m.root = bytes32(state[288:320]);
    }

    function _word(bytes calldata state, uint256 at) private pure returns (uint64) {
        return uint64(bytes8(state[at:at + 8]));
    }

    function _encode(Machine memory m) private pure returns (bytes memory out) {
        out = bytes.concat(bytes8(m.pc));
        for (uint256 i = 0; i < 32; i++) {
            out = bytes.concat(out, bytes8(m.x[i]));
        }
        out = bytes.concat(out, bytes8(m.cycles), bytes8(m.halt), bytes8(m.exit), m.root);
    }

    // ---- memory ----

    /// The root that the `n`th record of the proof leads to when its leaf
    /// holds `value`.
    function _rootWith(bytes calldata proof, uint256 n, uint256 leaf, bytes32 value) private pure returns (bytes32 h) {
        uint256 at = n * RECORD + 32;
        if (proof.length < at + 32 * DEPTH) revert BadProof();
        h = value;
        for (uint256 i = 0; i < DEPTH; i++) {
            bytes32 sibling = bytes32(proof[at + 32 * i:at + 32 * i + 32]);
            h = (leaf >> i) & 1 == 0 ? sha256(abi.encodePacked(h, sibling)) : sha256(abi.encodePacked(sibling, h));
        }
    }

    /// The leaf of the `n`th record, after checking that it is in memory.
    function _open(bytes32 root, bytes calldata proof, uint256 n, uint256 leaf) private pure returns (bytes32 value) {
        if (proof.length < n * RECORD + 32) revert BadProof();
        value = bytes32(proof[n * RECORD:n * RECORD + 32]);
        if (_rootWith(proof, n, leaf, value) != root) revert BadProof();
    }

    function _byte(bytes32 leaf, uint256 at) private pure returns (uint64) {
        return uint64(uint8(leaf[at]));
    }

    function _setByte(bytes32 leaf, uint256 at, uint64 b) private pure returns (bytes32) {
        uint256 shift = 8 * (31 - at);
        return bytes32((uint256(leaf) & ~(uint256(0xff) << shift)) | (uint256(b & 0xff) << shift));
    }

    /// Reads `size` bytes at `addr`, little endian. The data is the first
    /// record after the instruction, and a second one when it crosses a leaf.
    function _load(Machine memory m, bytes calldata proof, uint64 addr, uint64 size) private pure returns (uint64 v) {
        uint256 first = addr >> 5;
        uint256 last = (uint256(addr) + size - 1) >> 5;
        bytes32 a = _open(m.root, proof, 1, first);
        bytes32 b = last == first ? a : _open(m.root, proof, 2, last);
        m.records = last == first ? 2 : 3;
        for (uint256 i = 0; i < size; i++) {
            uint256 at = uint256(addr) + i;
            v |= _byte(at >> 5 == first ? a : b, at & 31) << uint64(8 * i);
        }
    }

    /// Writes the low `size` bytes of `v` at `addr` and moves the root. The
    /// second leaf is proven against the memory as the first write left it.
    function _store(Machine memory m, bytes calldata proof, uint64 addr, uint64 size, uint64 v) private pure {
        uint256 first = addr >> 5;
        uint256 last = (uint256(addr) + size - 1) >> 5;
        bytes32 leaf = _open(m.root, proof, 1, first);
        uint256 i = 0;
        for (; i < size && (uint256(addr) + i) >> 5 == first; i++) {
            leaf = _setByte(leaf, (uint256(addr) + i) & 31, v >> uint64(8 * i));
        }
        m.root = _rootWith(proof, 1, first, leaf);
        m.records = 2;
        if (last == first) return;
        m.records = 3;
        leaf = _open(m.root, proof, 2, last);
        for (; i < size; i++) {
            leaf = _setByte(leaf, (uint256(addr) + i) & 31, v >> uint64(8 * i));
        }
        m.root = _rootWith(proof, 2, last, leaf);
    }

    // ---- the step ----

    function _sext(uint64 v, uint64 width) private pure returns (uint64) {
        uint64 shift = 64 - width;
        return uint64(int64(v << shift) >> shift);
    }

    function _sext32(uint64 v) private pure returns (uint64) {
        return uint64(int64(int32(uint32(v))));
    }

    function _step(Machine memory m, bytes calldata proof) private pure {
        if (m.halt != RUNNING) return;
        if (m.pc % 4 != 0) {
            m.halt = FAULT_PC;
            return;
        }
        if (m.pc >= MEMORY) {
            m.halt = FAULT_MEMORY;
            return;
        }
        bytes32 leaf = _open(m.root, proof, 0, m.pc >> 5);
        m.records = 1;
        uint256 at = m.pc & 31;
        uint32 ins = uint32(_byte(leaf, at) | (_byte(leaf, at + 1) << 8) | (_byte(leaf, at + 2) << 16) | (_byte(leaf, at + 3) << 24));
        uint64 fault = _run(m, proof, ins);
        if (fault != RUNNING) m.halt = fault;
    }

    /// Runs one instruction. It returns why the machine halts, or RUNNING.
    /// A machine that halts keeps its registers and its program counter.
    function _run(Machine memory m, bytes calldata proof, uint32 ins) private pure returns (uint64) {
        unchecked {
            Decoded memory d;
            d.opcode = ins & 0x7f;
            d.rd = (ins >> 7) & 0x1f;
            d.f3 = (ins >> 12) & 7;
            d.f7 = ins >> 25;
            d.rs1 = m.x[(ins >> 15) & 0x1f];
            d.rs2 = m.x[(ins >> 20) & 0x1f];
            d.immI = _sext(ins >> 20, 12);
            d.next = m.pc + 4;
            d.writes = true;
            bool ok = true;

            if (d.opcode == 0x37) {
                d.result = _sext32(ins & 0xfffff000);
            } else if (d.opcode == 0x17) {
                d.result = m.pc + _sext32(ins & 0xfffff000);
            } else if (d.opcode == 0x6f) {
                d.result = d.next;
                d.next = m.pc
                    + _sext(
                        ((ins >> 31) << 20) | (((ins >> 12) & 0xff) << 12) | (((ins >> 20) & 1) << 11)
                            | (((ins >> 21) & 0x3ff) << 1),
                        21
                    );
            } else if (d.opcode == 0x67) {
                if (d.f3 != 0) return FAULT_INSTR;
                d.result = d.next;
                d.next = (d.rs1 + d.immI) & ~uint64(1);
            } else if (d.opcode == 0x63) {
                d.writes = false;
                bool taken;
                if (d.f3 == 0) taken = d.rs1 == d.rs2;
                else if (d.f3 == 1) taken = d.rs1 != d.rs2;
                else if (d.f3 == 4) taken = int64(d.rs1) < int64(d.rs2);
                else if (d.f3 == 5) taken = int64(d.rs1) >= int64(d.rs2);
                else if (d.f3 == 6) taken = d.rs1 < d.rs2;
                else if (d.f3 == 7) taken = d.rs1 >= d.rs2;
                else return FAULT_INSTR;
                if (taken) {
                    d.next = m.pc
                        + _sext(
                            ((ins >> 31) << 12) | (((ins >> 7) & 1) << 11) | (((ins >> 25) & 0x3f) << 5)
                                | (((ins >> 8) & 0xf) << 1),
                            13
                        );
                }
            } else if (d.opcode == 0x03) {
                if (d.f3 == 7) return FAULT_INSTR;
                uint64 size = uint64(1) << (d.f3 & 3);
                uint64 addr = d.rs1 + d.immI;
                if (addr >= MEMORY || size > MEMORY - addr) return FAULT_MEMORY;
                d.result = _load(m, proof, addr, size);
                if (d.f3 < 4) d.result = _sext(d.result, size * 8);
            } else if (d.opcode == 0x23) {
                d.writes = false;
                if (d.f3 > 3) return FAULT_INSTR;
                uint64 size = uint64(1) << d.f3;
                uint64 addr = d.rs1 + _sext(((ins >> 25) << 5) | ((ins >> 7) & 0x1f), 12);
                if (addr >= MEMORY || size > MEMORY - addr) return FAULT_MEMORY;
                _store(m, proof, addr, size, d.rs2);
            } else if (d.opcode == 0x13) {
                (d.result, ok) = _alu(d.f3, d.f7 & ~uint32(1), d.rs1, d.immI, d.immI & 0x3f, true);
            } else if (d.opcode == 0x1b) {
                (d.result, ok) = _alu32(d.f3, d.f7, d.rs1, d.immI, d.immI & 0x1f, true);
            } else if (d.opcode == 0x33) {
                if (d.f7 == 1) d.result = _muldiv(d.f3, d.rs1, d.rs2);
                else (d.result, ok) = _alu(d.f3, d.f7, d.rs1, d.rs2, d.rs2 & 0x3f, false);
            } else if (d.opcode == 0x3b) {
                if (d.f7 == 1) (d.result, ok) = _muldiv32(d.f3, d.rs1, d.rs2);
                else (d.result, ok) = _alu32(d.f3, d.f7, d.rs1, d.rs2, d.rs2 & 0x1f, false);
            } else if (d.opcode == 0x0f) {
                if (d.f3 > 1) return FAULT_INSTR;
                d.writes = false; // FENCE, FENCE.I: one hart, no cache of instructions
            } else if (d.opcode == 0x73) {
                if (ins != 0x73) return FAULT_INSTR;
                if (m.x[17] != 0) return FAULT_CALL;
                m.exit = m.x[10];
                m.cycles++;
                return EXITED;
            } else {
                return FAULT_INSTR;
            }
            if (!ok) return FAULT_INSTR;
            if (d.next % 4 != 0) return FAULT_PC; // a jump to the middle of an instruction
            if (d.writes && d.rd != 0) m.x[d.rd] = d.result;
            m.pc = d.next;
            m.cycles++;
            return RUNNING;
        }
    }

    function _alu(uint32 f3, uint32 f7, uint64 a, uint64 b, uint64 shamt, bool constant_)
        private
        pure
        returns (uint64, bool)
    {
        unchecked {
            bool plain = constant_ || f7 == 0;
            if (f3 == 0) {
                if (plain) return (a + b, true);
                if (f7 == 0x20) return (a - b, true);
            } else if (f3 == 1) {
                if (f7 == 0) return (a << shamt, true);
            } else if (f3 == 2) {
                if (plain) return (int64(a) < int64(b) ? 1 : 0, true);
            } else if (f3 == 3) {
                if (plain) return (a < b ? 1 : 0, true);
            } else if (f3 == 4) {
                if (plain) return (a ^ b, true);
            } else if (f3 == 5) {
                if (f7 == 0) return (a >> shamt, true);
                if (f7 == 0x20) return (uint64(int64(a) >> shamt), true);
            } else if (f3 == 6) {
                if (plain) return (a | b, true);
            } else {
                if (plain) return (a & b, true);
            }
            return (0, false);
        }
    }

    function _alu32(uint32 f3, uint32 f7, uint64 a, uint64 b, uint64 shamt, bool constant_)
        private
        pure
        returns (uint64, bool)
    {
        unchecked {
            uint32 x = uint32(a);
            if (f3 == 0) {
                if (constant_ || f7 == 0) return (_sext32(x + uint32(b)), true);
                if (f7 == 0x20) return (_sext32(x - uint32(b)), true);
            } else if (f3 == 1) {
                if (f7 == 0) return (_sext32(x << uint32(shamt)), true);
            } else if (f3 == 5) {
                if (f7 == 0) return (_sext32(x >> uint32(shamt)), true);
                if (f7 == 0x20) return (uint64(int64(int32(x) >> uint32(shamt))), true);
            }
            return (0, false);
        }
    }

    /// The M extension. Division by zero and overflow do not trap: the
    /// RISC-V specification gives them fixed results.
    function _muldiv(uint32 f3, uint64 a, uint64 b) private pure returns (uint64) {
        unchecked {
            int64 sa = int64(a);
            int64 sb = int64(b);
            if (f3 == 0) return a * b;
            if (f3 == 1) return uint64(uint256((int256(sa) * int256(sb)) >> 64));
            if (f3 == 2) return uint64(uint256((int256(sa) * int256(uint256(b))) >> 64));
            if (f3 == 3) return uint64((uint256(a) * uint256(b)) >> 64);
            if (f3 == 4) {
                if (b == 0) return type(uint64).max;
                if (sa == type(int64).min && sb == -1) return a;
                return uint64(sa / sb);
            }
            if (f3 == 5) return b == 0 ? type(uint64).max : a / b;
            if (f3 == 6) {
                if (b == 0) return a;
                if (sa == type(int64).min && sb == -1) return 0;
                return uint64(sa % sb);
            }
            return b == 0 ? a : a % b;
        }
    }

    function _muldiv32(uint32 f3, uint64 a, uint64 b) private pure returns (uint64, bool) {
        unchecked {
            uint32 x = uint32(a);
            uint32 y = uint32(b);
            int32 sx = int32(x);
            int32 sy = int32(y);
            if (f3 == 0) return (_sext32(x * y), true);
            if (f3 == 4) {
                if (y == 0) return (type(uint64).max, true);
                if (sx == type(int32).min && sy == -1) return (_sext32(x), true);
                return (uint64(int64(sx / sy)), true);
            }
            if (f3 == 5) return (y == 0 ? type(uint64).max : _sext32(x / y), true);
            if (f3 == 6) {
                if (y == 0) return (_sext32(x), true);
                if (sx == type(int32).min && sy == -1) return (0, true);
                return (uint64(int64(sx % sy)), true);
            }
            if (f3 == 7) return (y == 0 ? _sext32(x) : _sext32(x % y), true);
            return (0, false);
        }
    }
}
