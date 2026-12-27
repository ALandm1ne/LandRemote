import Foundation
import Security

/// The authenticated platform adapter owns enrollment. Reading a missing or
/// locked item never generates, replaces or logs an identity.
struct KeychainAdapter {
    enum Failure: Error { case locked, duplicate, invalid, unavailable }
    private let query: [String: Any] = [
        kSecClass as String: kSecClassGenericPassword,
        kSecAttrService as String: "LandRemote.Controller",
        kSecAttrAccount as String: "device-identity",
        kSecAttrSynchronizable as String: false
    ]

    func load() throws -> Data? {
        var attributes = query
        attributes[kSecReturnData as String] = true
        attributes[kSecMatchLimit as String] = kSecMatchLimitOne
        var item: CFTypeRef?
        switch SecItemCopyMatching(attributes as CFDictionary, &item) {
        case errSecSuccess:
            guard let data = item as? Data, !data.isEmpty else { throw Failure.invalid }
            return data
        case errSecItemNotFound: return nil
        case errSecInteractionNotAllowed, errSecNotAvailable: throw Failure.locked
        default: throw Failure.unavailable
        }
    }

    func enroll(_ identity: Data) throws {
        guard !identity.isEmpty else { throw Failure.invalid }
        var item = query
        item[kSecValueData as String] = identity
        item[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        switch SecItemAdd(item as CFDictionary, nil) {
        case errSecSuccess: return
        case errSecInteractionNotAllowed, errSecNotAvailable: throw Failure.locked
        case errSecDuplicateItem: throw Failure.duplicate
        default: throw Failure.unavailable
        }
    }
}
