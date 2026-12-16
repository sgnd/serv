// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

struct KeyValue {
    string key;
    string value;
}

/// @title ServSite: a web site that lives in a contract.
/// @notice Files are kept as contract code, the cheapest bytes that stay on
/// the chain for good. The site is read with one free call (`request`, the
/// interface of ERC-5219), so it needs no machine besides the chain's own
/// nodes. An app extends this contract and answers its own paths in
/// `_dynamic`; its data is its own storage.
abstract contract ServSite {
    struct File {
        string contentType;
        bytes32[] parts;
    }

    /// One part is the code of one contract: the code size limit minus the
    /// leading STOP byte that keeps the part from ever being run.
    uint256 public constant MAX_PART = 24575;

    address public immutable owner;
    /// Once true, the site can never change again: no key can replace it.
    bool public isSealed;

    mapping(bytes32 sum => address) public parts;
    mapping(string path => File) private files;

    event FileSet(string path, bytes32 digest);
    event FileRemoved(string path);
    event Sealed();

    error NotOwner();
    error SiteIsSealed();
    error BadPartSize();
    error UnknownPart(bytes32 sum);
    error NoContentType();
    error StoreFailed();

    modifier onlyOwner() {
        if (msg.sender != owner) revert NotOwner();
        if (isSealed) revert SiteIsSealed();
        _;
    }

    constructor() {
        owner = msg.sender;
    }

    /// Stores one part and returns its SHA-256. A part that is already
    /// stored costs nothing more than the call.
    function putPart(bytes calldata data) external onlyOwner returns (bytes32 sum) {
        if (data.length == 0 || data.length > MAX_PART) revert BadPartSize();
        sum = sha256(data);
        if (parts[sum] != address(0)) return sum;
        // Init code that returns "00 ‖ data" as the code of a new contract.
        bytes memory init = abi.encodePacked(hex"61", uint16(data.length + 1), hex"80600a3d393df300", data);
        address a;
        assembly {
            a := create(0, add(init, 32), mload(init))
        }
        if (a == address(0)) revert StoreFailed();
        parts[sum] = a;
    }

    /// Makes `path` the file made of `sums`, in order.
    function setFile(string calldata path, string calldata contentType, bytes32[] calldata sums) external onlyOwner {
        if (bytes(contentType).length == 0) revert NoContentType();
        for (uint256 i = 0; i < sums.length; i++) {
            if (parts[sums[i]] == address(0)) revert UnknownPart(sums[i]);
        }
        files[path] = File(contentType, sums);
        emit FileSet(path, fileDigest(path));
    }

    function removeFile(string calldata path) external onlyOwner {
        delete files[path];
        emit FileRemoved(path);
    }

    /// Ends every later change to the files. It cannot be undone.
    function seal() external onlyOwner {
        isSealed = true;
        emit Sealed();
    }

    /// SHA-256 of the content type and the part sums of `path`; zero when
    /// there is no such file. A deploy compares it to skip unchanged files.
    function fileDigest(string memory path) public view returns (bytes32) {
        File storage f = files[path];
        if (bytes(f.contentType).length == 0) return bytes32(0);
        return sha256(abi.encodePacked(f.contentType, f.parts));
    }

    /// ERC-4804: this contract answers web3:// addresses in the mode of ERC-5219.
    function resolveMode() external pure returns (bytes32) {
        return "5219";
    }

    /// ERC-5219: answers a request for the path made of `resource`.
    function request(string[] memory resource, KeyValue[] memory params)
        external
        view
        returns (uint256 statusCode, string memory body, KeyValue[] memory headers)
    {
        string memory contentType;
        bool handled;
        (handled, statusCode, body, contentType) = _dynamic(resource, params);
        if (!handled) {
            string memory path = _join(resource);
            if (bytes(path).length == 0) path = "index.html";
            if (bytes(files[path].contentType).length == 0) path = string.concat(path, "/index.html");
            File storage f = files[path];
            if (bytes(f.contentType).length == 0) {
                statusCode = 404;
                body = "not found";
                contentType = "text/plain; charset=utf-8";
            } else {
                statusCode = 200;
                body = _read(f);
                contentType = f.contentType;
            }
        }
        headers = new KeyValue[](1);
        headers[0] = KeyValue("Content-Type", contentType);
    }

    /// An app answers its own paths here. `handled` false falls through to the files.
    function _dynamic(string[] memory, KeyValue[] memory)
        internal
        view
        virtual
        returns (bool handled, uint256 statusCode, string memory body, string memory contentType)
    {
        return (false, 0, "", "");
    }

    function _join(string[] memory resource) private pure returns (string memory path) {
        for (uint256 i = 0; i < resource.length; i++) {
            path = i == 0 ? resource[i] : string.concat(path, "/", resource[i]);
        }
    }

    function _read(File storage f) private view returns (string memory) {
        uint256 total;
        uint256 n = f.parts.length;
        address[] memory at = new address[](n);
        for (uint256 i = 0; i < n; i++) {
            at[i] = parts[f.parts[i]];
            total += at[i].code.length - 1;
        }
        bytes memory out = new bytes(total);
        uint256 offset = 32;
        for (uint256 i = 0; i < n; i++) {
            address a = at[i];
            uint256 size = a.code.length - 1;
            assembly {
                extcodecopy(a, add(out, offset), 1, size)
            }
            offset += size;
        }
        return string(out);
    }
}
