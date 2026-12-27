import Foundation
import SwiftParser
import SwiftSyntax

// Reproduce conditional branches in the factory so swiftc chooses the active
// previews with the same target, imports and DEBUG setting as the view.
let source = try String(contentsOfFile: CommandLine.arguments[1], encoding: .utf8)
let tree = Parser.parse(source: source)
var count = 0

// Only try the synthesized empty initializer on a view with defaulted storage.
func canConstruct(_ type: StructDeclSyntax) -> Bool {
    guard type.genericParameterClause == nil else { return false }
    let initializers = type.memberBlock.members.compactMap { $0.decl.as(InitializerDeclSyntax.self) }
    if !initializers.isEmpty {
        return initializers.contains { $0.signature.parameterClause.parameters.allSatisfy { $0.defaultValue != nil } }
    }
    for member in type.memberBlock.members {
        guard let variable = member.decl.as(VariableDeclSyntax.self),
              !variable.modifiers.contains(where: { $0.name.text == "static" }) else { continue }
        if variable.bindings.contains(where: { $0.initializer == nil && $0.accessorBlock == nil }) {
            return false
        }
    }
    return true
}

func collect(_ items: CodeBlockItemListSyntax, fallback: Bool = false) -> String {
    var result = ""
    for item in items {
        if let condition = item.item.as(IfConfigDeclSyntax.self) {
            for clause in condition.clauses {
                result += clause.poundKeyword.text + " " + (clause.condition?.trimmedDescription ?? "") + "\n"
                if let nested = clause.elements?.as(CodeBlockItemListSyntax.self) {
                    result += collect(nested, fallback: fallback)
                }
            }
            result += "#endif\n"
            continue
        }
        if fallback {
            guard let type = item.item.as(StructDeclSyntax.self),
                  type.inheritanceClause?.inheritedTypes.contains(where: {
                      ["View", "SwiftUI.View"].contains($0.type.trimmedDescription)
                  }) == true, canConstruct(type) else { continue }
            let name = type.name.text
            result += "if previews.isEmpty { previews.append((\(String(reflecting: name)), { AnyView(\(name)()) })) }\n"
            continue
        }
        guard let macro = item.item.as(MacroExpansionExprSyntax.self),
              macro.macroName.text == "Preview", let body = macro.trailingClosure else { continue }
        count += 1
        let name = macro.arguments.first?.expression.as(StringLiteralExprSyntax.self)?.representedLiteralValue
        let label = name ?? "Preview \(count)"
        result += """
        @MainActor @ViewBuilder func make\(count)() -> some View {
        \(body.statements)
        }
        previews.append((\(String(reflecting: label)), { AnyView(make\(count)()) }))

        """
    }
    return result
}

var factory = collect(tree.statements)
if count == 0 {
    factory = collect(tree.statements, fallback: true)
}
let generated = """
\(source)

import SwiftUI
@MainActor func repoGoPreviews() -> [(String, @MainActor () -> AnyView)] {
    var previews: [(String, @MainActor () -> AnyView)] = []
    \(factory)
    return previews
}
"""
try generated.write(toFile: CommandLine.arguments[2], atomically: true, encoding: .utf8)
