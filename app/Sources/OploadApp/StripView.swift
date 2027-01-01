// From loading to expiry: the elapsed part, one mark per read and where the
// present is, with the times below. One sentence says it all to accessibility.
import OploadKit
import SwiftUI

struct StripView: View {
    let strip: PopoverModel.Strip

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        let theme = Theme(scheme, contrast)
        VStack(spacing: 6) {
            Canvas { context, size in
                let elapsed = CGRect(x: 0, y: 0, width: size.width * strip.now, height: size.height)
                context.fill(Path(elapsed), with: .color(theme.accent.opacity(0.16)))
                for mark in strip.marks {
                    let tick = CGRect(x: position(mark, size.width), y: 8, width: 2, height: 14)
                    context.fill(Path(roundedRect: tick, cornerRadius: 1), with: .color(theme.accent))
                }
                let present = CGRect(x: position(strip.now, size.width), y: 0, width: 2, height: size.height)
                context.fill(Path(present), with: .foreground)
            }
            .frame(height: 30)
            .background(.primary.opacity(0.08))
            .clipShape(.capsule)

            // Where the three do not fit on one line, the reads go below the times.
            ViewThatFits(in: .horizontal) {
                HStack {
                    Text(strip.loadedLabel)
                    Spacer()
                    reads
                    Spacer()
                    Text(strip.forgottenLabel)
                }
                VStack(spacing: 2) {
                    HStack {
                        Text(strip.loadedLabel)
                        Spacer()
                        Text(strip.forgottenLabel)
                    }
                    reads
                }
            }
            .font(.system(size: 11))
            .foregroundStyle(theme.popoverSecondary)
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(strip.sentence)
    }

    private var reads: some View {
        Text(strip.readsLabel).fontWeight(.semibold).foregroundStyle(Color.primary)
    }

    /// The left edge of a 2 pt line at `fraction`, inside the rounded ends.
    private func position(_ fraction: Double, _ width: CGFloat) -> CGFloat {
        min(max(width * fraction - 1, 4), width - 6)
    }
}
