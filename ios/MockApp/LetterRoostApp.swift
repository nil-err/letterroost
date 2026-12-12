import SwiftUI

@main
@MainActor
struct LetterRoostApp: App {
    @StateObject private var model = SyncModel()
    @Environment(\.scenePhase) private var phase

    var body: some Scene {
        WindowGroup {
            TabView {
                Letters(box: $model.box, archive: false)
                    .tabItem { Label("收件箱", systemImage: "tray") }
                Letters(box: $model.box, archive: true)
                    .tabItem { Label("归档", systemImage: "archivebox") }
                Preferences(box: $model.box)
                    .tabItem { Label("设置", systemImage: "gearshape") }
            }
            .modifier(PrivacyCover())
            .modifier(Notice(box: $model.box, inEditor: false))
            .sheet(item: $model.box.active) { initial in
                Editor(box: $model.box, draft: Binding(
                    get: { model.box.drafts.first { $0.id == initial.id } ?? initial },
                    set: { model.update($0) }
                ))
                .interactiveDismissDisabled()
                .modifier(PrivacyCover())
                .modifier(Notice(box: $model.box, inEditor: true))
            }
            .environmentObject(model)
            .task(id: phase) {
                guard phase == .active else { return }
                model.maintain()
                await model.refresh()
                while !Task.isCancelled {
                    do { try await Task.sleep(for: .seconds(30)) } catch { return }
                    model.maintain()
                }
            }
            .onOpenURL { model.box.open($0.absoluteString) }
        }
    }
}

struct PrivacyCover: ViewModifier {
    @Environment(\.scenePhase) private var phase

    func body(content: Self.Content) -> some View {
        content.overlay {
            if phase != .active {
                Color(uiColor: .systemBackground).ignoresSafeArea()
                    .overlay(Label("LetterRoost", systemImage: "archivebox").font(.title))
            }
        }
    }
}

struct Notice: ViewModifier {
    @Binding var box: Mailbox
    let inEditor: Bool

    func body(content: Self.Content) -> some View {
        content.alert("LetterRoost（信巢）· 本地演示", isPresented: Binding(
            get: { box.notice != nil && (box.active != nil) == inEditor },
            set: { if !$0 { box.notice = nil } }
        )) {
            Button("知道了", role: .cancel) {}
        } message: { Text(box.notice ?? "") }
    }
}

@MainActor
struct Preferences: View {
    @EnvironmentObject var model: SyncModel
    @Binding var box: Mailbox
    @State private var link = Mailto.sample

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    Label("LetterRoost（信巢）· 仅本地演示", systemImage: "archivebox.fill").font(.headline)
                    Text("仅使用虚构数据。仅连接本机模拟服务，不登录或投递。已选邮箱的草稿保存在本机。")
                }
                Section("离线与同步") {
                    Button("同步本机服务") { Task { await model.refresh() } }.disabled(model.refreshing)
                    ForEach(Account.allCases, id: \.self) { account in
                        Text(account.rawValue + " · " + (model.status[account] ?? "待同步"))
                        if let sync = model.stores[account], !sync.needsVerification, sync.cache.deniedCount == nil {
                            let cache = sync.cache
                            Text("待同步标记 \(cache.pending.count) 条").font(.caption)
                            Picker("缓存时间", selection: Binding(
                                get: { cache.days },
                                set: { days in model.edit(account) { try $0.configure(days: days, capacity: cache.capacity) } }
                            )) {
                                ForEach([7, 30, 90, 365], id: \.self) { Text("\($0) 天").tag($0) }
                            }
                            Picker("未固定邮件上限", selection: Binding(
                                get: { cache.capacity },
                                set: { limit in model.edit(account) { try $0.configure(days: cache.days, capacity: limit) } }
                            )) {
                                ForEach([100, 500, 1000], id: \.self) { Text("\($0) 封").tag($0) }
                            }
                            Button("清除缓存和固定，保留草稿与待同步标记") {
                                model.edit(account) { try $0.clearCache() }
                            }
                        }
                    }
                }
                Section("默认发件身份") {
                    ForEach(Identity.allCases, id: \.self) { identity in
                        Button {
                            box.preferred = identity
                        } label: {
                            VStack(alignment: .leading) {
                                Text(verbatim: identity.rawValue)
                                Text(identity.account.rawValue
                                     + (box.preferred == identity ? " · 默认" : "")
                                     + (box.eligible(identity) ? "" : " · 不可发送"))
                                    .font(.caption)
                            }
                        }
                        .disabled(!box.eligible(identity))
                    }
                }
                Section("模拟权限变更") {
                    Toggle("个人别名可发送", isOn: $box.aliasEnabled)
                    Toggle("工作室可建草稿", isOn: $box.studioDraft)
                    Toggle("工作室可发送", isOn: $box.studioSend)
                    Text("本机暂存独立于邮箱权限。身份失效时需重选。回复仅限原邮箱。").font(.footnote)
                }
                Section("测试 mailto 预填") {
                    TextField("输入虚构链接", text: $link, axis: .vertical)
                        .textInputAutocapitalization(.never).autocorrectionDisabled()
                    Button("打开可编辑草稿") { box.open(link) }
                    Text("未获得系统默认邮件资格。仅演示应用内预填。").font(.footnote)
                }
            }
            .navigationTitle("设置")
        }
    }
}
