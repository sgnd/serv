// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServRent} from "../ServRent.sol";
import {TestToken} from "./TestToken.sol";

address constant LOG = address(0x1061);

interface Vm {
    function warp(uint256) external;
}

/// A token that answers nothing, as some widely used ones do.
contract QuietToken {
    mapping(address => uint256) public balanceOf;

    constructor() {
        balanceOf[msg.sender] = 1_000_000e6;
    }

    function transfer(address to, uint256 amount) external {
        balanceOf[msg.sender] -= amount;
        balanceOf[to] += amount;
    }

    function transferFrom(address from, address to, uint256 amount) external {
        balanceOf[from] -= amount;
        balanceOf[to] += amount;
    }
}

/// A token that answers 2, answers two words, or pays again from inside
/// the payment and then fails.
contract OddToken {
    uint256 mode;
    ServRent rent;

    function set(uint256 mode_, ServRent rent_) external {
        mode = mode_;
        rent = rent_;
    }

    function transferFrom(address, address, uint256) external returns (bytes memory) {
        if (mode == 2) {
            rent.pay(LOG, keccak256("app"), 1, type(uint256).max);
            revert("no");
        }
        bytes memory answer = mode == 0 ? abi.encode(uint256(2)) : abi.encode(uint256(1), uint256(1));
        assembly {
            return(add(answer, 32), mload(answer))
        }
    }
}

/// A token that says no instead of failing.
contract RefusingToken {
    function transferFrom(address, address, uint256) external pure returns (bool) {
        return false;
    }
}

/// Someone who is not the keeper, with tokens of their own.
contract Renter {
    function pay(ServRent rent, TestToken token, bytes32 app, uint64 hours_, uint256 max) external returns (uint64) {
        token.approve(address(rent), max);
        return rent.pay(LOG, app, hours_, max);
    }

    function setRate(ServRent rent, uint256 rate) external {
        rent.setRate(rate);
    }

    function collect(ServRent rent, uint256 amount) external {
        rent.collect(address(this), amount);
    }

    function setNextKeeper(ServRent rent) external {
        rent.setNextKeeper(address(this));
    }

    function acceptKeeper(ServRent rent) external {
        rent.acceptKeeper();
    }
}

contract ServRentTest {
    Vm constant vm = Vm(address(uint160(uint256(keccak256("hevm cheat code")))));
    TestToken token;
    ServRent rent;
    Renter renter;
    bytes32 constant APP = keccak256("app");
    uint256 constant FLOOR = 1000;
    uint256 constant RATE = 2500;

    function setUp() public {
        vm.warp(1_700_000_000);
        token = new TestToken();
        rent = new ServRent(address(token), FLOOR, RATE);
        renter = new Renter();
        token.transfer(address(renter), 1_000_000_000);
    }

    function testHoursStartNowAndAddUp() public {
        require(rent.paidUntil(LOG, APP) == 0, "paid before any payment");
        uint64 until = renter.pay(rent, token, APP, 2, 5000);
        require(until == 1_700_000_000 + 7200 && rent.paidUntil(LOG, APP) == until, "two hours from now");
        require(token.balanceOf(address(rent)) == 5000, "the rent holds what was paid");
        require(token.balanceOf(address(renter)) == 1_000_000_000 - 5000, "the renter paid it");

        // More hours follow the ones already paid.
        vm.warp(1_700_000_000 + 3600);
        require(renter.pay(rent, token, APP, 1, 2500) == until + 3600, "the third hour follows");

        // After the rent ran out, new hours start now, not in the past.
        vm.warp(1_700_000_000 + 100_000);
        require(renter.pay(rent, token, APP, 1, 2500) == 1_700_000_000 + 100_000 + 3600, "an hour from now");

        // The same id in another log is another app: nobody rides on these hours.
        require(rent.paidUntil(address(0xbeef), APP) == 0, "another log was paid for");
        // The most hours of one payment.
        require(renter.pay(rent, token, keccak256("long"), 87_600, type(uint256).max) == uint64(block.timestamp) + 87_600 * 3600, "ten years");
        // Another app is another rent.
        require(rent.paidUntil(LOG, keccak256("other")) == 0, "another app was paid for");
    }

    function testAnyoneMayPayForAnApp() public {
        token.approve(address(rent), 2500);
        require(rent.pay(LOG, APP, 1, 2500) == 1_700_000_000 + 3600, "the keeper paid as a renter");
    }

    function testPaymentsThatAreRefused() public {
        try renter.pay(rent, token, APP, 0, 5000) { revert("no hours"); } catch (bytes memory err) { requireError(err, ServRent.BadHours.selector); }
        try renter.pay(rent, token, APP, 87_601, type(uint256).max) { revert("too many hours"); } catch (bytes memory err) { requireError(err, ServRent.BadHours.selector); }
        try renter.pay(rent, token, APP, 2, 4999) { revert("above the most agreed"); } catch (bytes memory err) { requireError(err, ServRent.TooCostly.selector); }
        require(rent.paidUntil(LOG, APP) == 0 && token.balanceOf(address(rent)) == 0, "a refused payment left a trace");

        // Not enough allowed: the token fails, and nothing is paid.
        token.approve(address(rent), 2499);
        try rent.pay(LOG, APP, 1, 2500) { revert("paid more than allowed"); } catch (bytes memory err) { requireError(err, ServRent.TransferFailed.selector); }
        require(rent.paidUntil(LOG, APP) == 0, "hours without payment");
    }

    function testTheRateHasAFloorAndAKeeper() public {
        try rent.setRate(FLOOR - 1) { revert("below the floor"); } catch (bytes memory err) { requireError(err, ServRent.BelowFloor.selector); }
        try renter.setRate(rent, 5000) { revert("a stranger set the rate"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        try renter.setNextKeeper(rent) { revert("a stranger named a keeper"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        try renter.acceptKeeper(rent) { revert("a stranger became keeper"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        rent.setRate(FLOOR);
        require(rent.rate() == FLOOR, "the floor itself is allowed");

        // Hours paid at the old rate stay paid; new hours cost the new rate.
        uint64 until = renter.pay(rent, token, APP, 1, FLOOR);
        rent.setRate(9000);
        require(rent.paidUntil(LOG, APP) == until, "a new rate changed paid hours");
        try renter.pay(rent, token, APP, 1, FLOOR) { revert("paid the old rate"); } catch (bytes memory err) { requireError(err, ServRent.TooCostly.selector); }
        require(renter.pay(rent, token, APP, 1, 9000) == until + 3600, "the new rate");
    }

    function testARentNeedsATokenAndAFloor() public {
        try new ServRent(address(0xbeef), FLOOR, RATE) { revert("no token there"); } catch (bytes memory err) { requireError(err, ServRent.NoToken.selector); }
        try new ServRent(address(token), 0, RATE) { revert("no floor"); } catch (bytes memory err) { requireError(err, ServRent.BelowFloor.selector); }
        try new ServRent(address(token), FLOOR, FLOOR - 1) { revert("a rate below the floor"); } catch (bytes memory err) { requireError(err, ServRent.BelowFloor.selector); }
    }

    function testTheKeeperCollects() public {
        renter.pay(rent, token, APP, 4, 10_000);
        try renter.collect(rent, 1) { revert("a stranger collected"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        uint256 before = token.balanceOf(address(this));
        rent.collect(address(this), 10_000);
        require(token.balanceOf(address(this)) == before + 10_000 && token.balanceOf(address(rent)) == 0, "collected");
        try rent.collect(address(this), 1) { revert("collected more than there is"); } catch (bytes memory err) { requireError(err, ServRent.TransferFailed.selector); }
        try rent.collect(address(0), 0) { revert("collected to nobody"); } catch (bytes memory err) { requireError(err, ServRent.NoReceiver.selector); }
        // A new keeper is keeper only once it accepts.
        rent.setNextKeeper(address(renter));
        rent.setRate(RATE);
        require(rent.keeper() == address(this), "named is not yet keeper");
        renter.acceptKeeper(rent);
        require(rent.keeper() == address(renter) && rent.nextKeeper() == address(0), "accepted");
        try rent.setRate(RATE) { revert("the old keeper still set the rate"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
    }

    function testTokensThatAnswerNothingOrNo() public {
        QuietToken quiet = new QuietToken();
        ServRent r = new ServRent(address(quiet), FLOOR, RATE);
        require(r.pay(LOG, APP, 1, RATE) == 1_700_000_000 + 3600 && quiet.balanceOf(address(r)) == RATE, "a quiet token");
        r.collect(address(this), RATE);

        // A token that answers something else than true, or calls back, pays for nothing.
        OddToken odd = new OddToken();
        ServRent o = new ServRent(address(odd), FLOOR, RATE);
        for (uint256 mode = 0; mode < 3; mode++) {
            odd.set(mode, o);
            try o.pay(LOG, APP, 1, RATE) { revert("paid with an odd token"); } catch {}
            require(o.paidUntil(LOG, APP) == 0, "hours from an odd token");
        }

        ServRent no = new ServRent(address(new RefusingToken()), FLOOR, RATE);
        try no.pay(LOG, APP, 1, RATE) { revert("paid with a token that said no"); } catch (bytes memory err) { requireError(err, ServRent.TransferFailed.selector); }
    }

    function requireError(bytes memory err, bytes4 want) private pure {
        require(err.length >= 4 && bytes4(err) == want, "another error than expected");
    }
}
