// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

import {ServSite, KeyValue} from "../ServSite.sol";
import {Guestbook} from "../../examples/guestbook-onchain/Guestbook.sol";

contract Visitor {
    function sign(Guestbook g, string calldata text) external returns (uint256) {
        return g.sign(text);
    }

    function putPart(Guestbook g, bytes calldata data) external {
        g.putPart(data);
    }
}

contract ServSiteTest {
    Guestbook site;
    Visitor visitor;

    function setUp() public {
        site = new Guestbook();
        visitor = new Visitor();
    }

    function get(string memory a) internal view returns (uint256, string memory, string memory) {
        string[] memory resource = new string[](bytes(a).length == 0 ? 0 : 1);
        if (resource.length == 1) resource[0] = a;
        (uint256 status, string memory body, KeyValue[] memory headers) = site.request(resource, new KeyValue[](0));
        require(headers.length == 1 && keccak256(bytes(headers[0].key)) == keccak256("Content-Type"), "headers");
        return (status, body, headers[0].value);
    }

    function eq(string memory a, string memory b) internal pure returns (bool) {
        return keccak256(bytes(a)) == keccak256(bytes(b));
    }

    function testFileOfSeveralPartsIsServed() public {
        bytes memory one = new bytes(24575);
        bytes memory two = new bytes(100);
        for (uint256 i = 0; i < one.length; i++) one[i] = bytes1(uint8(i % 251));
        for (uint256 i = 0; i < two.length; i++) two[i] = bytes1(uint8(200 + (i % 7)));
        bytes32[] memory sums = new bytes32[](2);
        sums[0] = site.putPart(one);
        sums[1] = site.putPart(two);
        require(sums[0] == sha256(one), "sum is not the SHA-256");
        address first = site.parts(sums[0]);
        require(site.putPart(one) == sums[0] && site.parts(sums[0]) == first, "a stored part was stored again");
        site.setFile("index.html", "text/html", sums);
        (uint256 status, string memory body, string memory ctype) = get("");
        require(status == 200 && eq(ctype, "text/html"), "status or type");
        require(keccak256(bytes(body)) == keccak256(abi.encodePacked(one, two)), "body is not the parts in order");
        require(site.fileDigest("index.html") == sha256(abi.encodePacked("text/html", sums)), "digest");
        (status,,) = get("missing");
        require(status == 404, "missing file is not 404");
    }

    function testDynamicPathsAndWrites() public {
        require(site.sign("first") == 1, "number");
        require(visitor.sign(site, "second") == 2, "anyone may sign");
        (uint256 status, string memory body,) = get("count");
        require(status == 200 && eq(body, "2"), "count");
        (, body,) = get("list");
        bytes memory b = bytes(body);
        require(b.length > 0 && b[b.length - 1] == "\n", "list");
        try site.sign("") {
            revert("empty message accepted");
        } catch (bytes memory err) {
            require(bytes4(err) == Guestbook.BadMessage.selector, "wrong error");
        }
    }

    function testOnlyTheOwnerChangesFilesAndSealIsFinal() public {
        try visitor.putPart(site, hex"01") {
            revert("a visitor stored a part");
        } catch (bytes memory err) {
            require(bytes4(err) == ServSite.NotOwner.selector, "wrong error");
        }
        bytes32[] memory sums = new bytes32[](1);
        sums[0] = site.putPart("hello");
        bytes32[] memory unknown = new bytes32[](1);
        unknown[0] = bytes32(uint256(1));
        try site.setFile("x", "text/plain", unknown) {
            revert("a file of an unknown part was accepted");
        } catch (bytes memory err) {
            require(bytes4(err) == ServSite.UnknownPart.selector, "wrong error");
        }
        site.setFile("a.txt", "text/plain", sums);
        site.seal();
        try site.removeFile("a.txt") {
            revert("a sealed site was changed");
        } catch (bytes memory err) {
            require(bytes4(err) == ServSite.SiteIsSealed.selector, "wrong error");
        }
        (uint256 status, string memory body,) = get("a.txt");
        require(status == 200 && eq(body, "hello"), "sealed site no longer serves");
        require(site.sign("still open") == 1, "sealing the files must not stop the app");
    }
}
