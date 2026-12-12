import SwiftUI

struct Recipients: View {
    let content: Content

    var body: some View {
        Text(verbatim: "收件人  " + content.to)
        if !content.cc.isEmpty { Text(verbatim: "抄送  " + content.cc) }
        if !content.bcc.isEmpty { Text(verbatim: "密送  " + content.bcc) }
    }
}

struct Editor: View {
    @Binding var box: Mailbox
    @Binding var draft: Draft
    @State private var review: Draft?
    @State private var closing = false

    var body: some View {
        NavigationStack {
            if let review {
                confirmation(review)
            } else {
                form
            }
        }
    }

    private var form: some View {
        Form {
            Section("发件人") {
                Menu {
                    ForEach(Identity.allCases, id: \.self) { identity in
                        Button(identity.rawValue) { draft.identity = identity }
                            .disabled(!box.eligible(identity, for: draft.source))
                    }
                } label: {
                    Label(draft.identity?.rawValue ?? "请选择发件身份", systemImage: "person.crop.circle")
                }
                if let source = draft.source { Text("来源邮箱 · " + source.rawValue) }
                if let selected = draft.identity, !box.eligible(selected, for: draft.source) {
                    Text("身份已失效，请重选或在设置中检查权限。").foregroundStyle(.red)
                }
            }
            Section("多个地址用英文逗号分隔") {
                TextField("收件人", text: $draft.content.to, axis: .vertical)
                TextField("抄送", text: $draft.content.cc, axis: .vertical)
                TextField("密送", text: $draft.content.bcc, axis: .vertical)
            }
            .keyboardType(.emailAddress).textInputAutocapitalization(.never).autocorrectionDisabled()
            Section {
                TextField("主题", text: $draft.content.subject)
                TextField("正文", text: $draft.content.body, axis: .vertical).lineLimit(6...)
            }
            Section {
                if !draft.content.canSubmit {
                    Text("请填写有效收件人，检查抄送、密送和主题。仅支持普通英文邮箱地址。")
                }
                Text("选择邮箱后草稿仅存本机，不会实际发送。")
                Button("测试打开另一封示例链接") { box.open(Mailto.sample) }
            }.font(.footnote)
        }
        .navigationTitle("写信").navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                Button("取消") { closing = true }
                    .confirmationDialog("保留本机草稿？", isPresented: $closing, titleVisibility: .visible) {
                        Button("保留草稿") { box.active = nil }
                        Button("放弃此稿", role: .destructive) { box.cancel(draft) }
                        Button("继续编辑", role: .cancel) {}
                    }
            }
            ToolbarItem(placement: .confirmationAction) {
                Button("核对") { review = draft }.disabled(!box.ready(draft))
            }
        }
    }

    private func confirmation(_ snapshot: Draft) -> some View {
        List {
            Section("请核对全部地址") {
                Text(verbatim: "发件人  " + (snapshot.identity?.rawValue ?? "未选择"))
                Recipients(content: snapshot.content)
            }
            Section("主题与正文") {
                Text(verbatim: snapshot.content.subject.isEmpty ? "无主题" : snapshot.content.subject).bold()
                Text(verbatim: snapshot.content.body)
            }
            Section {
                Button("确认模拟发送") {
                    if !box.simulateConfirmed(snapshot) {
                        review = nil
                        box.notice = "草稿或权限已变化，请重新核对。"
                    }
                }.disabled(!box.ready(snapshot))
                Text("仅添加到本机「已发送」，不会联系收件人。").font(.footnote)
            }
        }
        .navigationTitle("核对邮件").navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .cancellationAction) {
                Button("返回编辑") { review = nil }
            }
        }
    }
}
