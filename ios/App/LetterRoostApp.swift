import SwiftUI

extension Color {
    // Unified LetterRoost brand blue (#1D4ED8), matching the Web client.
    static let brandBlue = Color(red: 29.0 / 255.0, green: 78.0 / 255.0, blue: 216.0 / 255.0)
}

@main
@MainActor
struct LetterRoostApp: App {
    @StateObject private var session = WebSession()
    @Environment(\.scenePhase) private var phase

    var body: some Scene {
        WindowGroup {
            ZStack {
                if session.connected {
                    Inbox(session: session)
                } else {
                    LoginView(session: session)
                }
                if phase != .active {
                    Color(uiColor: .systemBackground).ignoresSafeArea()
                        .overlay { Image(systemName: "envelope.fill").font(.largeTitle).foregroundStyle(Color.brandBlue) }
                        .allowsHitTesting(false)
                }
            }
            .tint(Color.brandBlue)
        }
    }
}

@MainActor
private struct LoginView: View {
    @ObservedObject var session: WebSession
    @State private var address = ""
    @State private var busy = false
    @State private var failure: String?

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 20) {
                Image(systemName: "envelope.open.fill")
                    .font(.system(size: 40))
                    .foregroundStyle(.white)
                    .frame(width: 80, height: 80)
                    .background(Color.brandBlue, in: RoundedRectangle(cornerRadius: 23))
                VStack(alignment: .leading, spacing: 6) {
                    Text("LetterRoost（信巢）").font(.title.bold())
                    Text("统一邮件归档与安全工作台").font(.subheadline).foregroundStyle(.secondary)
                }
                VStack(alignment: .leading, spacing: 10) {
                    Text("服务器地址").font(.headline)
                    TextField("https://mail.example.com", text: $address)
                        .keyboardType(.URL).textInputAutocapitalization(.never).autocorrectionDisabled()
                        .padding().background(.background, in: RoundedRectangle(cornerRadius: 14))
                        .submitLabel(.go).onSubmit(connect)
                    Text("仅连接你信任的 HTTPS 服务器。请在打开的网页中登录。")
                        .foregroundStyle(.secondary).font(.footnote)
                }.padding(.top, 20)
                if let failure { Text(failure).font(.callout).foregroundStyle(.red) }
                Button(action: connect) {
                    HStack {
                        if busy { ProgressView().tint(.white) }
                        Text(busy ? "正在连接…" : "继续网页登录").bold()
                    }.frame(maxWidth: .infinity, minHeight: 32)
                }.buttonStyle(.borderedProminent).controlSize(.large).disabled(busy || server.isEmpty)
            }.padding(28).padding(.top, 64)
        }
        .background(Color(uiColor: .systemGroupedBackground))
    }

    private var server: String { address.trimmingCharacters(in: .whitespacesAndNewlines) }

    private func connect() {
        guard !busy, !server.isEmpty else { return }
        busy = true
        failure = nil
        Task {
            defer { busy = false }
            do { try await session.connect(server) }
            catch { failure = error.localizedDescription }
        }
    }
}
