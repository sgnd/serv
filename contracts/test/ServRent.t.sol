// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServRent} from "../ServRent.sol";
import {TestToken} from "./TestToken.sol";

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
        return rent.pay(app, hours_, max);
    }

    function setRate(ServRent rent, uint256 rate) external {
        rent.setRate(rate);
    }

    function collect(ServRent rent, uint256 amount) external {
        rent.collect(address(this), amount);
    }

    function setKeeper(ServRent rent) external {
        rent.setKeeper(address(this));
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
        token.transfer(address(renter), 10_000_000);
    }

    function testHoursStartNowAndAddUp() public {
        require(rent.paidUntil(APP) == 0, "paid before any payment");
        uint64 until = renter.pay(rent, token, APP, 2, 5000);
        require(until == 1_700_000_000 + 7200 && rent.paidUntil(APP) == until, "two hours from now");
        require(token.balanceOf(address(rent)) == 5000, "the rent holds what was paid");
        require(token.balanceOf(address(renter)) == 10_000_000 - 5000, "the renter paid it");

        // More hours follow the ones already paid.
        vm.warp(1_700_000_000 + 3600);
        require(renter.pay(rent, token, APP, 1, 2500) == until + 3600, "the third hour follows");

        // After the rent ran out, new hours start now, not in the past.
        vm.warp(1_700_000_000 + 100_000);
        require(renter.pay(rent, token, APP, 1, 2500) == 1_700_000_000 + 100_000 + 3600, "an hour from now");

        // Another app is another rent.
        require(rent.paidUntil(keccak256("other")) == 0, "another app was paid for");
    }

    function testAnyoneMayPayForAnApp() public {
        token.approve(address(rent), 2500);
        require(rent.pay(APP, 1, 2500) == 1_700_000_000 + 3600, "the keeper paid as a renter");
    }

    function testPaymentsThatAreRefused() public {
        try renter.pay(rent, token, APP, 0, 5000) { revert("no hours"); } catch (bytes memory err) { requireError(err, ServRent.BadHours.selector); }
        try renter.pay(rent, token, APP, 87_601, type(uint256).max) { revert("too many hours"); } catch (bytes memory err) { requireError(err, ServRent.BadHours.selector); }
        try renter.pay(rent, token, APP, 2, 4999) { revert("above the most agreed"); } catch (bytes memory err) { requireError(err, ServRent.TooCostly.selector); }
        require(rent.paidUntil(APP) == 0 && token.balanceOf(address(rent)) == 0, "a refused payment left a trace");

        // Not enough allowed: the token fails, and nothing is paid.
        token.approve(address(rent), 2499);
        try rent.pay(APP, 1, 2500) { revert("paid more than allowed"); } catch (bytes memory err) { requireError(err, ServRent.TransferFailed.selector); }
        require(rent.paidUntil(APP) == 0, "hours without payment");
    }

    function testTheRateHasAFloorAndAKeeper() public {
        try rent.setRate(FLOOR - 1) { revert("below the floor"); } catch (bytes memory err) { requireError(err, ServRent.BelowFloor.selector); }
        try renter.setRate(rent, 5000) { revert("a stranger set the rate"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        try renter.setKeeper(rent) { revert("a stranger became keeper"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
        try rent.setKeeper(address(0)) { revert("no keeper"); } catch (bytes memory err) { requireError(err, ServRent.NoKeeper.selector); }
        rent.setRate(FLOOR);
        require(rent.rate() == FLOOR, "the floor itself is allowed");

        // Hours paid at the old rate stay paid; new hours cost the new rate.
        uint64 until = renter.pay(rent, token, APP, 1, FLOOR);
        rent.setRate(9000);
        require(rent.paidUntil(APP) == until, "a new rate changed paid hours");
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
        rent.setKeeper(address(renter));
        try rent.setRate(RATE) { revert("the old keeper still set the rate"); } catch (bytes memory err) { requireError(err, ServRent.NotKeeper.selector); }
    }

    function testTokensThatAnswerNothingOrNo() public {
        QuietToken quiet = new QuietToken();
        ServRent r = new ServRent(address(quiet), FLOOR, RATE);
        require(r.pay(APP, 1, RATE) == 1_700_000_000 + 3600 && quiet.balanceOf(address(r)) == RATE, "a quiet token");
        r.collect(address(this), RATE);

        ServRent no = new ServRent(address(new RefusingToken()), FLOOR, RATE);
        try no.pay(APP, 1, RATE) { revert("paid with a token that said no"); } catch (bytes memory err) { requireError(err, ServRent.TransferFailed.selector); }
    }

    function requireError(bytes memory err, bytes4 want) private pure {
        require(err.length >= 4 && bytes4(err) == want, "another error than expected");
    }
}
