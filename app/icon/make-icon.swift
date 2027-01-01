// make-icon.swift: draw the app's icon, a key dropping into a tray, and write
// Opload.icns beside this file. Run: swift app/icon/make-icon.swift
import CoreGraphics
import Foundation
import ImageIO

struct Failure: Error, CustomStringConvertible {
    let description: String
}

let space = CGColorSpace(name: CGColorSpace.sRGB)!

func colour(_ hex: UInt32) -> CGColor {
    let parts = [16, 8, 0].map { CGFloat((hex >> $0) & 0xFF) / 255 }
    return CGColor(colorSpace: space, components: parts + [1])!
}

let plateColour = colour(0x17201A)
let trayColour = colour(0xF6F5F1)
let keyColour = colour(0xA6E36E)

// The drawing on its grid, y growing downwards.
struct Drawing {
    let width: CGFloat
    let tray: CGPath
    let key: CGPath
}

// The tray: down the left side, round the corner, along, round, and up.
func tray(left: CGFloat, right: CGFloat, top: CGFloat, turn: CGFloat) -> CGPath {
    let path = CGMutablePath()
    let bottom: CGFloat = 78
    path.move(to: CGPoint(x: left, y: top))
    path.addLine(to: CGPoint(x: left, y: turn))
    path.addQuadCurve(to: CGPoint(x: 34, y: bottom), control: CGPoint(x: left, y: bottom))
    path.addLine(to: CGPoint(x: 66, y: bottom))
    path.addQuadCurve(to: CGPoint(x: right, y: turn), control: CGPoint(x: right, y: bottom))
    path.addLine(to: CGPoint(x: right, y: top))
    return path
}

// The key: the ring around (50,28), the shaft under it, and teeth to the right.
func key(radius: CGFloat, shaftEnd: CGFloat, teeth: [(y: CGFloat, end: CGFloat)]) -> CGPath {
    let path = CGMutablePath()
    path.addEllipse(in: CGRect(x: 50 - radius, y: 28 - radius, width: 2 * radius, height: 2 * radius))
    path.move(to: CGPoint(x: 50, y: 28 + radius))
    path.addLine(to: CGPoint(x: 50, y: shaftEnd))
    for tooth in teeth {
        path.move(to: CGPoint(x: 50, y: tooth.y))
        path.addLine(to: CGPoint(x: tooth.end, y: tooth.y))
    }
    return path
}

// For 64 px and up.
let large = Drawing(
    width: 7,
    tray: tray(left: 26, right: 74, top: 60, turn: 70),
    key: key(radius: 9, shaftEnd: 64, teeth: [(50, 59), (59, 56)]))
// For the 16 and 32 px images.
let small = Drawing(
    width: 10,
    tray: tray(left: 24, right: 76, top: 58, turn: 68),
    key: key(radius: 8, shaftEnd: 60, teeth: [(50, 60)]))

func image(pixels: Int) throws -> CGImage {
    guard
        let context = CGContext(
            data: nil, width: pixels, height: pixels, bitsPerComponent: 8, bytesPerRow: 0,
            space: space, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
    else { throw Failure(description: "no bitmap context of \(pixels) px") }
    context.setShouldAntialias(true)

    // A 1024 canvas with y growing downwards.
    context.translateBy(x: 0, y: CGFloat(pixels))
    context.scaleBy(x: CGFloat(pixels) / 1024, y: -CGFloat(pixels) / 1024)

    let plate = CGRect(x: 100, y: 100, width: 824, height: 824)
    context.addPath(CGPath(roundedRect: plate, cornerWidth: 185, cornerHeight: 185, transform: nil))
    context.setFillColor(plateColour)
    context.fillPath()

    // Grid 6...94 is the plate; stroke widths scale with the coordinates.
    context.translateBy(x: plate.minX, y: plate.minY)
    context.scaleBy(x: plate.width / 88, y: plate.height / 88)
    context.translateBy(x: -6, y: -6)

    let drawing = pixels >= 64 ? large : small
    context.setLineWidth(drawing.width)
    context.setLineCap(.round)
    context.setLineJoin(.round)
    for (path, stroke) in [(drawing.tray, trayColour), (drawing.key, keyColour)] {
        context.addPath(path)
        context.setStrokeColor(stroke)
        context.strokePath()
    }

    guard let result = context.makeImage() else {
        throw Failure(description: "no image of \(pixels) px")
    }
    return result
}

func writePNG(_ image: CGImage, to url: URL) throws {
    guard let destination = CGImageDestinationCreateWithURL(url as CFURL, "public.png" as CFString, 1, nil)
    else { throw Failure(description: "cannot create \(url.lastPathComponent)") }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination) else {
        throw Failure(description: "cannot write \(url.lastPathComponent)")
    }
}

func makeIcon() throws {
    let files = FileManager.default
    let temporary = files.temporaryDirectory.appendingPathComponent("opload-icon-\(UUID().uuidString)")
    let iconset = temporary.appendingPathComponent("Opload.iconset")
    try files.createDirectory(at: iconset, withIntermediateDirectories: true)
    defer { try? files.removeItem(at: temporary) }

    for points in [16, 32, 128, 256, 512] {
        for scale in [1, 2] {
            let suffix = scale == 1 ? "" : "@\(scale)x"
            try writePNG(
                image(pixels: points * scale),
                to: iconset.appendingPathComponent("icon_\(points)x\(points)\(suffix).png"))
        }
    }

    let output = URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("Opload.icns")
    let iconutil = Process()
    iconutil.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
    iconutil.arguments = ["-c", "icns", "-o", output.path, iconset.path]
    try iconutil.run()
    iconutil.waitUntilExit()
    guard iconutil.terminationStatus == 0 else {
        throw Failure(description: "iconutil exited with \(iconutil.terminationStatus)")
    }
}

do {
    try makeIcon()
} catch {
    FileHandle.standardError.write(Data("make-icon: \(error)\n".utf8))
    exit(1)
}
