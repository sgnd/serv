// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

/// @title ServLog: one ordered, append-only log per app.
/// @notice The log is the only thing serv keeps on the chain. Entry data
/// lives in the event; the contract stores one hash and one counter per app,
/// so the cost of a write does not grow with the size of the app.
/// internal/chain/chain.go (Link) computes the same head off the chain.
contract ServLog {
    struct App {
        address owner;
        uint64 count;
        bytes32 head;
    }

    uint256 public constant MAX_ENTRY_SIZE = 64 * 1024;

    mapping(bytes32 app => App) public apps;
    mapping(bytes32 app => mapping(address account => bool)) public writers;

    event Created(bytes32 indexed app, address indexed owner);
    event WriterSet(bytes32 indexed app, address indexed account, bool allowed);
    event Appended(bytes32 indexed app, uint64 indexed seq, address indexed sender, uint64 time, bytes data);

    error AppExists();
    error NotOwner();
    error NotWriter();
    error BadEntrySize();

    function create(bytes32 app) external {
        if (apps[app].owner != address(0)) revert AppExists();
        apps[app].owner = msg.sender;
        writers[app][msg.sender] = true;
        emit Created(app, msg.sender);
    }

    function setWriter(bytes32 app, address account, bool allowed) external {
        if (apps[app].owner != msg.sender) revert NotOwner();
        writers[app][account] = allowed;
        emit WriterSet(app, account, allowed);
    }

    function append(bytes32 app, bytes calldata data) external returns (uint64 seq) {
        if (!writers[app][msg.sender]) revert NotWriter();
        if (data.length == 0 || data.length > MAX_ENTRY_SIZE) revert BadEntrySize();
        App storage a = apps[app];
        seq = a.count;
        uint64 time = uint64(block.timestamp);
        a.head = sha256(abi.encodePacked(a.head, seq, time, msg.sender, sha256(data)));
        a.count = seq + 1;
        emit Appended(app, seq, msg.sender, time, data);
    }
}
