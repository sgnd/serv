// SPDX-License-Identifier: AGPL-3.0-only
pragma solidity ^0.8.24;

/// @title ServRent: an app is rented by the hour, paid in advance.
/// @notice The owner of an app, or anyone else, pays for a number of hours
/// in one token (a stablecoin). The people who use the app pay nothing. A
/// node serves an app while its rent is paid. What was paid is not paid
/// back: the hours were bought.
contract ServRent {
    /// The token the rent is paid in. It must move exactly the amount asked
    /// for: a token that keeps a fee on a transfer is the wrong one.
    address public immutable token;
    /// The least rate per hour, in the smallest unit of the token. It is the
    /// cost of running an app; a rate below it would be a loss.
    uint256 public immutable floor;
    /// Sets the rate and collects what was paid.
    address public keeper;
    /// The price of one hour, in the smallest unit of the token.
    uint256 public rate;
    /// The second up to which the rent of an app is paid.
    mapping(bytes32 app => uint64) public paidUntil;

    /// The most hours one payment buys: ten years.
    uint64 public constant MAX_HOURS = 87_600;

    event Paid(bytes32 indexed app, address indexed payer, uint64 hours_, uint256 cost, uint64 until);
    event RateSet(uint256 rate);
    event KeeperSet(address indexed keeper);
    event Collected(address indexed to, uint256 amount);

    error NotKeeper();
    error BelowFloor();
    error BadHours();
    error TooCostly();
    error NoToken();
    error NoKeeper();
    error TransferFailed();

    constructor(address token_, uint256 floor_, uint256 rate_) {
        if (token_.code.length == 0) revert NoToken();
        if (floor_ == 0 || rate_ < floor_) revert BelowFloor();
        token = token_;
        floor = floor_;
        rate = rate_;
        keeper = msg.sender;
        emit KeeperSet(msg.sender);
        emit RateSet(rate_);
    }

    modifier onlyKeeper() {
        if (msg.sender != keeper) revert NotKeeper();
        _;
    }

    /// A new rate holds for payments from now on. Hours already paid stay paid.
    function setRate(uint256 rate_) external onlyKeeper {
        if (rate_ < floor) revert BelowFloor();
        rate = rate_;
        emit RateSet(rate_);
    }

    function setKeeper(address keeper_) external onlyKeeper {
        if (keeper_ == address(0)) revert NoKeeper();
        keeper = keeper_;
        emit KeeperSet(keeper_);
    }

    /// Pays for hours_ more hours of app. They start now, or where the paid
    /// hours end when that is later. maxCost is the most the payer agrees
    /// to: the rate may have changed since they looked.
    function pay(bytes32 app, uint64 hours_, uint256 maxCost) external returns (uint64 until) {
        if (hours_ == 0 || hours_ > MAX_HOURS) revert BadHours();
        uint256 cost = rate * hours_;
        if (cost > maxCost) revert TooCostly();
        uint64 from = paidUntil[app];
        if (from < block.timestamp) from = uint64(block.timestamp);
        until = from + hours_ * 3600;
        paidUntil[app] = until;
        emit Paid(app, msg.sender, hours_, cost, until);
        _move(abi.encodeWithSignature("transferFrom(address,address,uint256)", msg.sender, address(this), cost));
    }

    function collect(address to, uint256 amount) external onlyKeeper {
        if (to == address(0)) revert NoKeeper();
        emit Collected(to, amount);
        _move(abi.encodeWithSignature("transfer(address,uint256)", to, amount));
    }

    /// Calls the token. Some tokens answer nothing where others answer true.
    function _move(bytes memory call) private {
        (bool ok, bytes memory answer) = token.call(call);
        if (!ok || (answer.length != 0 && (answer.length != 32 || abi.decode(answer, (uint256)) != 1))) {
            revert TransferFailed();
        }
    }
}
