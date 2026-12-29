import SwiftUI

/// Standard horizontal wrapping flow layout for recipient chips.
public struct ChipFlowLayout: Layout {
    public var horizontalSpacing: CGFloat
    public var verticalSpacing: CGFloat

    public init(horizontalSpacing: CGFloat = 6, verticalSpacing: CGFloat = 6) {
        self.horizontalSpacing = horizontalSpacing
        self.verticalSpacing = verticalSpacing
    }

    public func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let maxWidth = proposal.width ?? .infinity
        var currentX: CGFloat = 0
        var currentY: CGFloat = 0
        var lineHeight: CGFloat = 0
        var usedWidth: CGFloat = 0

        for subview in subviews {
            let size = subview.sizeThatFits(.unspecified)
            if currentX > 0 && currentX + size.width > maxWidth {
                currentX = 0
                currentY += lineHeight + verticalSpacing
                lineHeight = 0
            }
            usedWidth = max(usedWidth, currentX + size.width)
            currentX += size.width + horizontalSpacing
            lineHeight = max(lineHeight, size.height)
        }
        return CGSize(width: min(maxWidth, usedWidth), height: currentY + lineHeight)
    }

    public func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        var currentX = bounds.minX
        var currentY = bounds.minY
        var lineHeight: CGFloat = 0

        for subview in subviews {
            let size = subview.sizeThatFits(.unspecified)
            if currentX > bounds.minX && currentX + size.width > bounds.maxX {
                currentX = bounds.minX
                currentY += lineHeight + verticalSpacing
                lineHeight = 0
            }
            subview.place(at: CGPoint(x: currentX, y: currentY), proposal: ProposedViewSize(size))
            currentX += size.width + horizontalSpacing
            lineHeight = max(lineHeight, size.height)
        }
    }
}

/// Tokenized recipient field with quote-aware chip parsing and local contact autocomplete.
@MainActor
public struct RecipientTokenField: View {
    let title: String
    @Binding var rawLine: String
    let session: SessionCoordinator

    @State private var tokens: [RecipientToken] = []
    @State private var draftInput = ""
    @State private var suggestions: [ContactEntry] = []
    @State private var inspectingToken: RecipientToken?
    @FocusState private var inputFocused: Bool

    public init(title: String, rawLine: Binding<String>, session: SessionCoordinator) {
        self.title = title
        self._rawLine = rawLine
        self.session = session
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack(alignment: .top, spacing: DesignTokens.Spacing.sm) {
                Text(title)
                    .font(.subheadline)
                    .foregroundStyle(DesignTokens.textSecondary)
                    .frame(width: 48, alignment: .leading)
                    .padding(.top, 6)

                VStack(alignment: .leading, spacing: 6) {
                    ChipFlowLayout(horizontalSpacing: 6, verticalSpacing: 6) {
                        ForEach(tokens) { token in
                            chipView(token)
                        }

                        TextField(tokens.isEmpty ? "输入姓名或邮箱" : "添加…", text: $draftInput)
                            .textFieldStyle(.plain)
                            .font(.subheadline)
                            .lrEmailKeyboard()
                            .focused($inputFocused)
                            .frame(minWidth: 110)
                            .padding(.vertical, 4)
                            .onSubmit {
                                commitDraftInput()
                            }
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)

                    if !suggestions.isEmpty && inputFocused {
                        suggestionsList
                    }
                }
            }
        }
        .onAppear {
            syncTokensFromRawLine()
        }
        .onChange(of: rawLine) { _, newValue in
            let currentJoined = joinedWithDraft()
            if newValue != currentJoined {
                syncTokensFromRawLine()
            }
        }
        .onChange(of: draftInput) { _, newValue in
            if shouldAutoCommit(newValue) {
                commitDraftInput()
            } else {
                rawLine = joinedWithDraft()
                updateSuggestions(for: newValue)
            }
        }
        .onChange(of: inputFocused) { _, focused in
            if !focused {
                commitDraftInput()
                suggestions = []
            } else {
                updateSuggestions(for: draftInput)
            }
        }
        .popover(item: $inspectingToken) { token in
            VStack(alignment: .leading, spacing: DesignTokens.Spacing.sm) {
                if let name = token.displayName, !name.isEmpty {
                    Text(name)
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(DesignTokens.textPrimary)
                }
                Text(token.address.isEmpty ? token.raw : token.address)
                    .font(.caption.monospaced())
                    .foregroundStyle(token.isValid ? DesignTokens.textSecondary : DesignTokens.danger)
                    .textSelection(.enabled)
                if !token.isValid {
                    Text("邮箱格式不合法，请修改或移除。")
                        .font(.caption)
                        .foregroundStyle(DesignTokens.danger)
                }
                HStack {
                    Button("复制") {
                        PlatformClipboard.copy(token.address.isEmpty ? token.raw : token.address)
                        inspectingToken = nil
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)

                    Button("移除", role: .destructive) {
                        removeToken(token)
                        inspectingToken = nil
                    }
                    .buttonStyle(.bordered)
                    .controlSize(.small)
                }
            }
            .padding(DesignTokens.Spacing.md)
            .frame(minWidth: 220)
        }
    }

    private func chipView(_ token: RecipientToken) -> some View {
        HStack(spacing: 4) {
            if !token.isValid {
                Image(systemName: "exclamationmark.triangle.fill")
                    .font(.caption2)
                    .foregroundStyle(DesignTokens.danger)
            }
            Button {
                inspectingToken = token
            } label: {
                Text(token.chipLabel)
                    .font(.caption.weight(.medium))
                    .foregroundStyle(token.isValid ? DesignTokens.brand : DesignTokens.danger)
                    .lineLimit(1)
            }
            .buttonStyle(.plain)

            Button {
                removeToken(token)
            } label: {
                Image(systemName: "xmark")
                    .font(.system(size: 9, weight: .bold))
                    .foregroundStyle(token.isValid ? DesignTokens.brand.opacity(0.75) : DesignTokens.danger)
                    .padding(3)
            }
            .buttonStyle(.plain)
            .accessibilityLabel("移除 \(token.chipLabel)")
        }
        .padding(.leading, 9)
        .padding(.trailing, 6)
        .padding(.vertical, 4)
        .background(token.isValid ? DesignTokens.brandSoft : DesignTokens.dangerSoft, in: Capsule())
        .overlay(
            Capsule().stroke(
                token.isValid ? DesignTokens.brand.opacity(0.25) : DesignTokens.danger.opacity(0.6),
                lineWidth: 1
            )
        )
    }

    private var suggestionsList: some View {
        VStack(spacing: 0) {
            ForEach(Array(suggestions.enumerated()), id: \.element.id) { index, entry in
                Button {
                    selectSuggestion(entry)
                } label: {
                    HStack(spacing: DesignTokens.Spacing.sm) {
                        AvatarCircleView(
                            seedKey: entry.address,
                            displayName: entry.name.isEmpty ? entry.address : entry.name,
                            size: 24
                        )
                        VStack(alignment: .leading, spacing: 1) {
                            if !entry.name.isEmpty {
                                Text(entry.name)
                                    .font(.caption.weight(.semibold))
                                    .foregroundStyle(DesignTokens.textPrimary)
                                    .lineLimit(1)
                            }
                            Text(entry.address)
                                .font(.caption2)
                                .foregroundStyle(DesignTokens.textSecondary)
                                .lineLimit(1)
                        }
                        Spacer()
                    }
                    .padding(.horizontal, 10)
                    .padding(.vertical, 7)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                if index < suggestions.count - 1 {
                    Divider()
                }
            }
        }
        .background(
            DesignTokens.bgElevated,
            in: RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
        )
        .overlay(
            RoundedRectangle(cornerRadius: DesignTokens.Radius.control, style: .continuous)
                .stroke(DesignTokens.borderStrong, lineWidth: 1)
        )
    }

    private func shouldAutoCommit(_ text: String) -> Bool {
        guard let last = text.last else { return false }
        guard ",;，；".contains(last) || last.isNewline else { return false }
        // Only auto-commit when quotes are balanced so `"Chen, Li"` is never split prematurely.
        var quoteCount = 0
        var escaped = false
        for ch in text.dropLast() {
            if !escaped && ch == "\"" { quoteCount += 1 }
            escaped = !escaped && ch == "\\"
        }
        return quoteCount % 2 == 0
    }

    private func commitDraftInput() {
        let trimmed = draftInput.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else {
            draftInput = ""
            return
        }
        let parsed = RecipientParser.parseList(trimmed)
        for token in parsed {
            if !tokens.contains(where: { $0.address.lowercased() == token.address.lowercased() && !token.address.isEmpty }) {
                tokens.append(token)
            }
        }
        draftInput = ""
        suggestions = []
        rawLine = RecipientParser.join(tokens)
    }

    private func selectSuggestion(_ entry: ContactEntry) {
        let token = RecipientToken(
            raw: entry.formattedAddress,
            displayName: entry.name.isEmpty ? nil : entry.name,
            address: entry.address,
            isValid: true
        )
        if !tokens.contains(where: { $0.address.lowercased() == token.address.lowercased() }) {
            tokens.append(token)
        }
        draftInput = ""
        suggestions = []
        rawLine = RecipientParser.join(tokens)
    }

    private func removeToken(_ token: RecipientToken) {
        tokens.removeAll { $0.id == token.id }
        rawLine = joinedWithDraft()
    }

    private func syncTokensFromRawLine() {
        tokens = RecipientParser.parseList(rawLine)
        draftInput = ""
    }

    private func joinedWithDraft() -> String {
        let base = RecipientParser.join(tokens)
        let extra = draftInput.trimmingCharacters(in: .whitespacesAndNewlines)
        if extra.isEmpty { return base }
        if base.isEmpty { return extra }
        return "\(base), \(extra)"
    }

    private func updateSuggestions(for query: String) {
        let q = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !q.isEmpty, let scope = session.currentScope else {
            suggestions = []
            return
        }
        let existing = Set(tokens.map { $0.address.lowercased() })
        Task {
            let results = await session.contactIndex.suggest(
                query: q,
                excluding: existing,
                scope: scope,
                limit: 5
            )
            if draftInput.trimmingCharacters(in: .whitespacesAndNewlines) == q {
                suggestions = results
            }
        }
    }
}
