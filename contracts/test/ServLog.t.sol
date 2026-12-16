// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServLog} from "../ServLog.sol";

/// A second account, to act as someone who is not the owner.
contract Stranger {
    function append(ServLog log, bytes32 app, bytes calldata data) external returns (uint64) {
        return log.append(app, data);
    }

    function setWriter(ServLog log, bytes32 app, address account) external {
        log.setWriter(app, account, true);
    }
}

contract ServLogTest {
    ServLog log;
    Stranger stranger;
    bytes32 constant APP = keccak256("app");

    function setUp() public {
        log = new ServLog();
        stranger = new Stranger();
        log.create(APP);
    }

    function testAppendChainsTheHead() public {
        bytes memory one = hex"01";
        bytes memory two = hex"0203";
        require(log.append(APP, one) == 0, "first seq");
        require(log.append(APP, two) == 1, "second seq");
        uint64 time = uint64(block.timestamp);
        bytes32 head = sha256(abi.encodePacked(bytes32(0), uint64(0), time, address(this), sha256(one)));
        head = sha256(abi.encodePacked(head, uint64(1), time, address(this), sha256(two)));
        (address owner, uint64 count, bytes32 got) = log.apps(APP);
        require(owner == address(this), "owner");
        require(count == 2, "count");
        require(got == head, "head");
    }

    function testCreateTwiceReverts() public {
        try log.create(APP) {
            revert("created twice");
        } catch (bytes memory err) {
            require(bytes4(err) == ServLog.AppExists.selector, "wrong error");
        }
    }

    function testStrangerCannotAppendUntilAllowed() public {
        try stranger.append(log, APP, hex"01") {
            revert("stranger appended");
        } catch (bytes memory err) {
            require(bytes4(err) == ServLog.NotWriter.selector, "wrong error");
        }
        log.setWriter(APP, address(stranger), true);
        require(stranger.append(log, APP, hex"01") == 0, "allowed writer");
    }

    function testStrangerCannotSetWriters() public {
        try stranger.setWriter(log, APP, address(stranger)) {
            revert("stranger set a writer");
        } catch (bytes memory err) {
            require(bytes4(err) == ServLog.NotOwner.selector, "wrong error");
        }
    }

    function testEntrySizeLimits() public {
        try log.append(APP, "") {
            revert("empty entry accepted");
        } catch (bytes memory err) {
            require(bytes4(err) == ServLog.BadEntrySize.selector, "wrong error");
        }
        log.append(APP, new bytes(64 * 1024));
        try log.append(APP, new bytes(64 * 1024 + 1)) {
            revert("oversized entry accepted");
        } catch (bytes memory err) {
            require(bytes4(err) == ServLog.BadEntrySize.selector, "wrong error");
        }
    }
}
