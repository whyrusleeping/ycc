import XCTest

@testable import Ycc

final class KeyboardOverlapTests: XCTestCase {
    private let inner = CGRect(x: 0, y: 0, width: 951, height: 669)

    func testDockedKeyboardOverlapsAboveBottomInset() {
        let keyboard = CGRect(x: 0, y: 361, width: 951, height: 308)
        XCTAssertEqual(KeyboardObserver.overlap(of: keyboard, in: inner, bottomInset: 21), 287)
    }

    /// The stray frames UIKit posts while a window moves between a foldable's
    /// displays once stranded the composer under the navigation bar.
    func testZeroHeightFramesFromDisplayChangesDoNotOverlap() {
        let aboveTop = CGRect(x: 273, y: -24, width: 662, height: 0)
        let otherDisplayBottom = CGRect(x: 0, y: 466, width: 678, height: 0)
        XCTAssertEqual(KeyboardObserver.overlap(of: aboveTop, in: inner, bottomInset: 21), 0)
        XCTAssertEqual(KeyboardObserver.overlap(of: otherDisplayBottom, in: inner, bottomInset: 21), 0)
    }
}
