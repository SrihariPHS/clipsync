import AppKit
import ClipSyncCore
import XCTest
@testable import ClipSync

final class ClipboardMonitorTests: XCTestCase {
    private let pasteboard = NSPasteboard.withUniqueName()
    private lazy var monitor = ClipboardMonitor(identity: PeerIdentity(id: "me", name: "Me"), pasteboard: pasteboard) { _ in }

    override func setUp() {
        pasteboard.clearContents()
        pasteboard.setString("mine", forType: .string)
    }

    override func tearDown() { pasteboard.releaseGlobally() }

    func testAPictureThatCannotBeReadLeavesTheClipboardAlone() {
        let broken = Clip(kind: .image, imageData: Data("not a picture".utf8), originID: "other", originName: "Other")
        XCTAssertFalse(monitor.apply(broken))
        XCTAssertEqual(pasteboard.string(forType: .string), "mine")
    }

    func testAReceivedCopyReplacesTheClipboard() {
        XCTAssertTrue(monitor.apply(Clip(kind: .text, text: "theirs", originID: "other", originName: "Other")))
        XCTAssertEqual(pasteboard.string(forType: .string), "theirs")
    }
}
