// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServCourt, IStepJudge} from "../ServCourt.sol";

interface Vm {
    function warp(uint256) external;
    function deal(address, uint256) external;
    function prank(address) external;
    function expectRevert(bytes4) external;
}

/// A machine simple enough to follow by hand: its state is one number and a
/// step adds one. Its "hash" is the number itself.
contract CountingJudge is IStepJudge {
    function step(bytes calldata state, bytes calldata) external pure returns (bytes32 before, bytes32 next) {
        uint256 n = abi.decode(state, (uint256));
        return (bytes32(n), bytes32(n + 1));
    }
}

contract ServCourtTest {
    Vm constant vm = Vm(address(uint160(uint256(keccak256("hevm cheat code")))));
    uint256 constant STAKE = 1 ether;
    uint64 constant WINDOW = 1 hours;
    address constant NODE = address(0xA11CE);
    address constant WATCHER = address(0xB0B);

    ServCourt court;

    function setUp() public {
        court = new ServCourt(new CountingJudge(), STAKE, WINDOW);
        vm.deal(NODE, 10 ether);
        vm.deal(WATCHER, 10 ether);
    }

    function claimAs(address who, uint256 start, uint256 end, uint64 steps) internal returns (uint256) {
        vm.prank(who);
        return court.claim{value: STAKE}(bytes32(start), bytes32(end), steps);
    }

    /// Plays the game to one step. `honestUntil` is the last step at which the
    /// node's hashes are right: from there on it is `off` too high. The
    /// watcher answers truthfully. Returns the state both agreed on.
    function play(uint256 id, uint256 start, uint64 steps, uint64 honestUntil, uint256 off) internal returns (uint256) {
        uint64 agree = 0;
        uint64 differ = steps;
        while (differ - agree > 1) {
            uint64 middle = agree + (differ - agree) / 2;
            uint256 claimed = start + middle + (middle > honestUntil ? off : 0);
            vm.prank(NODE);
            court.bisect(id, bytes32(claimed));
            bool agrees = claimed == start + middle;
            vm.prank(WATCHER);
            court.answer(id, agrees);
            if (agrees) agree = middle;
            else differ = middle;
        }
        return start + agree;
    }

    function status(uint256 id) internal view returns (ServCourt.Status s) {
        return court.statusOf(id);
    }

    function testAWrongNodeLosesItsStake() public {
        // 1000 steps from 7 should end at 1007. The node says 1012: wrong from step 600 on.
        uint256 id = claimAs(NODE, 7, 1012, 1000);
        vm.prank(WATCHER);
        court.challenge{value: STAKE}(id);
        uint256 agreed = play(id, 7, 1000, 599, 5);
        require(agreed == 7 + 599, "the game did not find the first wrong step");
        court.prove(id, abi.encode(agreed), ""); // anyone may call
        require(status(id) == ServCourt.Status.Rejected, "wrong claim not rejected");
        require(court.owed(WATCHER) == 2 * STAKE && court.owed(NODE) == 0, "stakes went to the wrong side");
        vm.prank(WATCHER);
        court.withdraw();
        require(WATCHER.balance == 11 ether && court.owed(WATCHER) == 0, "watcher was not paid");
    }

    function testARightNodeKeepsItsStakeAndTheClaimStaysOpen() public {
        uint256 id = claimAs(NODE, 7, 1007, 1000);
        vm.prank(WATCHER);
        court.challenge{value: STAKE}(id);
        // The watcher lies: it disagrees at every middle.
        uint64 differ = 1000;
        while (differ > 1) {
            differ = differ / 2;
            vm.prank(NODE);
            court.bisect(id, bytes32(uint256(7 + differ)));
            vm.prank(WATCHER);
            court.answer(id, false);
        }
        vm.prank(NODE);
        court.prove(id, abi.encode(uint256(7)), "");
        require(court.owed(NODE) == STAKE, "the node did not win the challenger's stake");
        require(status(id) == ServCourt.Status.Open && !court.isFinal(id), "a won dispute must not make the claim final");
        // Final only after a whole window without a challenge.
        vm.expectRevert(ServCourt.TooEarly.selector);
        court.timeout(id);
        vm.warp(block.timestamp + WINDOW + 1);
        court.timeout(id);
        require(court.isFinal(id) && court.owed(NODE) == 2 * STAKE, "claim not final or stake not returned");
    }

    function testAClaimerThatStopsAnsweringIsRejected() public {
        uint256 id = claimAs(NODE, 7, 9999, 1000); // wrong
        vm.prank(WATCHER);
        court.challenge{value: STAKE}(id);
        vm.warp(block.timestamp + WINDOW + 1);
        vm.prank(NODE);
        vm.expectRevert(ServCourt.TooLate.selector);
        court.bisect(id, bytes32(uint256(507)));
        court.timeout(id);
        require(status(id) == ServCourt.Status.Rejected, "claimer missed its move and was not rejected");
        require(court.owed(WATCHER) == 2 * STAKE, "watcher did not win");
    }

    function testAChallengerThatStopsAnsweringLoses() public {
        uint256 id = claimAs(NODE, 7, 1007, 1000);
        vm.prank(WATCHER);
        court.challenge{value: STAKE}(id);
        vm.prank(NODE);
        court.bisect(id, bytes32(uint256(507)));
        vm.warp(block.timestamp + WINDOW + 1);
        vm.prank(WATCHER);
        vm.expectRevert(ServCourt.TooLate.selector);
        court.answer(id, false);
        court.timeout(id);
        require(court.owed(NODE) == STAKE && status(id) == ServCourt.Status.Open, "silent challenger did not lose");
    }

    function testRules() public {
        vm.prank(NODE);
        vm.expectRevert(ServCourt.WrongStake.selector);
        court.claim{value: STAKE - 1}(bytes32(uint256(1)), bytes32(uint256(2)), 1);
        vm.prank(NODE);
        vm.expectRevert(ServCourt.NothingToClaim.selector);
        court.claim{value: STAKE}(bytes32(uint256(1)), bytes32(uint256(1)), 0);

        uint256 id = claimAs(NODE, 7, 8, 1);
        vm.prank(WATCHER);
        vm.expectRevert(ServCourt.WrongStake.selector);
        court.challenge{value: 1}(id);
        vm.prank(WATCHER);
        court.challenge{value: STAKE}(id);
        vm.prank(WATCHER);
        vm.expectRevert(ServCourt.WrongStatus.selector);
        court.challenge{value: STAKE}(id); // one game at a time
        vm.prank(WATCHER);
        vm.expectRevert(ServCourt.NotYourTurn.selector);
        court.answer(id, true);
        vm.prank(NODE);
        vm.expectRevert(ServCourt.NotOneStep.selector);
        court.bisect(id, bytes32(0)); // one step: nothing to halve
        vm.expectRevert(ServCourt.NotTheAgreedState.selector);
        court.prove(id, abi.encode(uint256(99)), ""); // a state nobody agreed on
        court.prove(id, abi.encode(uint256(7)), "");
        require(court.owed(NODE) == STAKE, "a right one-step claim lost");

        uint256 late = claimAs(NODE, 1, 2, 1);
        vm.warp(block.timestamp + WINDOW + 1);
        vm.prank(WATCHER);
        vm.expectRevert(ServCourt.TooLate.selector);
        court.challenge{value: STAKE}(late);
    }
}
