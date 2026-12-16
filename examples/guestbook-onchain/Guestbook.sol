// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServSite, KeyValue} from "../../contracts/ServSite.sol";

/// A guestbook with no server at all: the page is the site's files, the
/// messages are this contract's storage, and the list is computed by a free
/// read on any node of the chain.
contract Guestbook is ServSite {
    struct Message {
        address sender;
        uint64 time;
        string text;
    }

    Message[] public messages;

    event Signed(uint256 indexed number, address indexed sender);

    error BadMessage();

    /// A write: anyone signs with their own account and pays for it.
    function sign(string calldata text) external returns (uint256 number) {
        if (bytes(text).length == 0 || bytes(text).length > 280) revert BadMessage();
        messages.push(Message(msg.sender, uint64(block.timestamp), text));
        number = messages.length;
        emit Signed(number, msg.sender);
    }

    /// The most messages one read of /list returns, so that a long guestbook
    /// can never make the read too large for a node to answer.
    uint256 public constant LIST_MAX = 50;

    /// The dynamic paths: /list (the newest LIST_MAX messages, oldest first)
    /// and /count.
    function _dynamic(string[] memory resource, KeyValue[] memory)
        internal
        view
        override
        returns (bool, uint256, string memory, string memory)
    {
        if (resource.length != 1) return (false, 0, "", "");
        bytes32 name = keccak256(bytes(resource[0]));
        if (name == keccak256("count")) {
            return (true, 200, _decimal(messages.length), "text/plain; charset=utf-8");
        }
        if (name == keccak256("list")) {
            string memory out;
            uint256 from = messages.length > LIST_MAX ? messages.length - LIST_MAX : 0;
            for (uint256 i = from; i < messages.length; i++) {
                Message storage m = messages[i];
                out = string.concat(out, _decimal(m.time), " ", _hex(m.sender), " ", m.text, "\n");
            }
            return (true, 200, out, "text/plain; charset=utf-8");
        }
        return (false, 0, "", "");
    }

    function _decimal(uint256 n) private pure returns (string memory) {
        if (n == 0) return "0";
        uint256 digits;
        for (uint256 t = n; t != 0; t /= 10) digits++;
        bytes memory out = new bytes(digits);
        for (; n != 0; n /= 10) out[--digits] = bytes1(uint8(48 + (n % 10)));
        return string(out);
    }

    function _hex(address a) private pure returns (string memory) {
        bytes memory out = new bytes(40);
        bytes16 alphabet = "0123456789abcdef";
        uint160 v = uint160(a);
        for (uint256 i = 40; i > 0; i--) {
            out[i - 1] = alphabet[v & 0xf];
            v >>= 4;
        }
        return string(out);
    }
}
