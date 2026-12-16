// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

interface IStepJudge {
    function step(bytes calldata state, bytes calldata proof) external view returns (bytes32 before, bytes32 next);
}

/// Where a node answers for the results it posts.
///
/// A node claims: "the machine whose hash is `start` has the hash `end` after
/// `steps` steps", and puts up a stake. Anyone who ran the same machine and
/// got another hash may challenge with the same stake. The two then halve
/// the run until they disagree about one single step, and the judge of one
/// step (ServStep) takes that step on this chain. The one who was wrong
/// loses the stake to the other. A claim that no one challenges for a whole
/// window, also after a challenge that failed, is final.
///
/// Nothing here trusts a node, a server or an owner: the contract has no
/// owner and no way to change its rules.
contract ServCourt {
    IStepJudge public immutable judge;
    uint256 public immutable stake; // what each side puts up, in wei
    uint64 public immutable window; // seconds to challenge a claim, and to make each move

    enum Status {
        None,
        Open, // posted, may be challenged
        Disputed, // a game is running
        Final, // nobody proved it wrong
        Rejected // proven wrong, or its claimer stopped answering
    }

    enum Turn {
        Claimer, // must give the hash at the middle, or prove the last step
        Challenger // must say whether it agrees with that hash
    }

    struct Claim {
        address claimer;
        bytes32 start;
        bytes32 end;
        uint64 steps;
        uint64 deadline; // for a challenge, then for the next move
        Status status;
        // The game: both agree on the hash at agreeStep and disagree on the
        // claimer's hash at differStep.
        address challenger;
        Turn turn;
        uint64 agreeStep;
        uint64 differStep;
        bytes32 agreeHash;
        bytes32 differHash;
        bytes32 middleHash; // the claimer's hash at the middle, waiting for an answer
    }

    Claim[] internal claims;
    mapping(address => uint256) public owed; // winnings and returned stakes, to withdraw

    event Claimed(uint256 indexed id, address indexed claimer, bytes32 start, bytes32 end, uint64 steps);
    event Challenged(uint256 indexed id, address indexed challenger);
    event Bisected(uint256 indexed id, uint64 step, bytes32 hash);
    event Answered(uint256 indexed id, bool agrees, uint64 agreeStep, uint64 differStep);
    event Settled(uint256 indexed id, Status status, address indexed winner);

    error WrongStake();
    error NothingToClaim();
    error WrongStatus();
    error TooLate();
    error TooEarly();
    error NotYourTurn();
    error NotOneStep();
    error NotTheAgreedState();
    error PayFailed();
    error NoStakeOrNoWindow();

    constructor(IStepJudge judge_, uint256 stake_, uint64 window_) {
        if (stake_ == 0 || window_ == 0) revert NoStakeOrNoWindow();
        judge = judge_;
        stake = stake_;
        window = window_;
    }

    function count() external view returns (uint256) {
        return claims.length;
    }

    /// Posts a result and puts up the stake.
    function claim(bytes32 start, bytes32 end, uint64 steps) external payable returns (uint256 id) {
        if (msg.value != stake) revert WrongStake();
        if (steps == 0) revert NothingToClaim();
        id = claims.length;
        Claim storage c = claims.push();
        c.claimer = msg.sender;
        c.start = start;
        c.end = end;
        c.steps = steps;
        c.deadline = uint64(block.timestamp) + window;
        c.status = Status.Open;
        emit Claimed(id, msg.sender, start, end, steps);
    }

    /// Says the result is wrong and puts up the same stake. The claimer moves first.
    function challenge(uint256 id) external payable {
        Claim storage c = claims[id];
        if (c.status != Status.Open) revert WrongStatus();
        if (block.timestamp > c.deadline) revert TooLate();
        if (msg.value != stake) revert WrongStake();
        c.status = Status.Disputed;
        c.challenger = msg.sender;
        c.agreeHash = c.start;
        c.differStep = c.steps;
        c.differHash = c.end;
        c.turn = Turn.Claimer;
        c.deadline = uint64(block.timestamp) + window;
        emit Challenged(id, msg.sender);
    }

    /// The claimer gives its hash at the middle of the steps still in dispute.
    function bisect(uint256 id, bytes32 middleHash) external {
        Claim storage c = claims[id];
        if (c.status != Status.Disputed) revert WrongStatus();
        if (msg.sender != c.claimer || c.turn != Turn.Claimer) revert NotYourTurn();
        if (block.timestamp > c.deadline) revert TooLate();
        if (c.differStep - c.agreeStep < 2) revert NotOneStep();
        c.middleHash = middleHash;
        c.turn = Turn.Challenger;
        c.deadline = uint64(block.timestamp) + window;
        emit Bisected(id, _middle(c), middleHash);
    }

    /// The challenger says whether it has the same hash at the middle. The
    /// dispute goes on in the half where the two still differ.
    function answer(uint256 id, bool agrees) external {
        Claim storage c = claims[id];
        if (c.status != Status.Disputed) revert WrongStatus();
        if (msg.sender != c.challenger || c.turn != Turn.Challenger) revert NotYourTurn();
        if (block.timestamp > c.deadline) revert TooLate();
        if (agrees) {
            c.agreeStep = _middle(c);
            c.agreeHash = c.middleHash;
        } else {
            c.differStep = _middle(c);
            c.differHash = c.middleHash;
        }
        c.turn = Turn.Claimer;
        c.deadline = uint64(block.timestamp) + window;
        emit Answered(id, agrees, c.agreeStep, c.differStep);
    }

    /// Ends a dispute that is down to one step: the judge takes that step
    /// from the state both agreed on. Anyone may call this; the claimer has
    /// to, or it loses when its time is up.
    function prove(uint256 id, bytes calldata state, bytes calldata proof) external {
        Claim storage c = claims[id];
        if (c.status != Status.Disputed) revert WrongStatus();
        if (c.turn != Turn.Claimer || c.differStep - c.agreeStep != 1) revert NotOneStep();
        if (block.timestamp > c.deadline) revert TooLate();
        (bytes32 before, bytes32 next) = judge.step(state, proof);
        if (before != c.agreeHash) revert NotTheAgreedState();
        _settle(id, c, next == c.differHash);
    }

    /// Ends what has run out of time: an unchallenged claim becomes final,
    /// and in a dispute the side that did not move loses.
    function timeout(uint256 id) external {
        Claim storage c = claims[id];
        if (block.timestamp <= c.deadline) revert TooEarly();
        if (c.status == Status.Open) {
            c.status = Status.Final;
            owed[c.claimer] += stake;
            emit Settled(id, Status.Final, c.claimer);
        } else if (c.status == Status.Disputed) {
            _settle(id, c, c.turn == Turn.Challenger);
        } else {
            revert WrongStatus();
        }
    }

    /// Takes out what the contract owes the caller.
    function withdraw() external {
        uint256 amount = owed[msg.sender];
        owed[msg.sender] = 0;
        (bool ok,) = msg.sender.call{value: amount}("");
        if (!ok) revert PayFailed();
    }

    function statusOf(uint256 id) external view returns (Status) {
        return claims[id].status;
    }

    /// What was claimed, and until when the next move may be made.
    function claimOf(uint256 id)
        external
        view
        returns (address claimer, bytes32 start, bytes32 end, uint64 steps, uint64 deadline)
    {
        Claim storage c = claims[id];
        return (c.claimer, c.start, c.end, c.steps, c.deadline);
    }

    /// Where a dispute stands: who moves, the step both agree on and the
    /// step they differ on, with the hashes.
    function gameOf(uint256 id)
        external
        view
        returns (address challenger, Turn turn, uint64 agreeStep, uint64 differStep, bytes32 agreeHash, bytes32 differHash)
    {
        Claim storage c = claims[id];
        return (c.challenger, c.turn, c.agreeStep, c.differStep, c.agreeHash, c.differHash);
    }

    /// The step in the middle of what is still in dispute, and the hash the
    /// claimer gave for it (meaningful while the challenger is to answer).
    function middleOf(uint256 id) external view returns (uint64 step, bytes32 hash) {
        Claim storage c = claims[id];
        return (_middle(c), c.middleHash);
    }

    /// Whether a claim stands: nobody proved it wrong in time.
    function isFinal(uint256 id) external view returns (bool) {
        return claims[id].status == Status.Final;
    }

    function _middle(Claim storage c) private view returns (uint64) {
        return c.agreeStep + (c.differStep - c.agreeStep) / 2;
    }

    /// A claimer that wins a dispute is not yet right about the whole run:
    /// the challenger may have been a friend who lost on purpose. So the claim
    /// only takes the loser's stake and is open to the next challenger again.
    function _settle(uint256 id, Claim storage c, bool claimerWins) private {
        if (claimerWins) {
            owed[c.claimer] += stake;
            c.status = Status.Open;
            c.deadline = uint64(block.timestamp) + window;
            c.challenger = address(0);
            c.agreeStep = 0;
            emit Settled(id, Status.Open, c.claimer);
        } else {
            owed[c.challenger] += 2 * stake;
            c.status = Status.Rejected;
            emit Settled(id, Status.Rejected, c.challenger);
        }
    }
}
