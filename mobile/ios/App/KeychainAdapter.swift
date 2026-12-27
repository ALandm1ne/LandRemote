import Foundation
import Security
import LandRemoteCore
#if canImport(Controller)
import Controller
extension KeychainAdapter: ControllerSecretStoreProtocol {}
#endif

final class KeychainAdapter: NSObject {
    private let bridge = SecretStoreBridge(KeychainItems())

    @objc func available() -> Bool { bridge.available() }
    @objc func get(_ key: String?) throws -> Data { try bridge.get(key) }
    @objc func put(_ key: String?, value: Data?) throws { try bridge.put(key, value: value) }
    @objc func delete(_ key: String?) throws { try bridge.delete(key) }
}

private struct KeychainItems: SecretStorage {
    private func query(_ key: String) -> [String: Any] {
        // Keep the pre-existing identity account. Token keys are scoped by Go to
        // an exact signal endpoint, certificate policy and random reference.
        let account = key == "landremote.controller.ed25519.v1" ? "device-identity" : key
        return [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: "LandRemote.Controller",
            kSecAttrAccount as String: account,
            kSecAttrSynchronizable as String: false
        ]
    }

    private func check(_ status: OSStatus) throws {
        switch status {
        case errSecSuccess: return
        case errSecInteractionNotAllowed, errSecNotAvailable: throw ControllerFailure.storeLocked
        default: throw ControllerFailure.secretStoreUnavailable
        }
    }

    func read(_ key: String) throws -> Data? {
        var attributes = query(key)
        attributes[kSecReturnData as String] = true
        attributes[kSecMatchLimit as String] = kSecMatchLimitOne
        var item: CFTypeRef?
        let status = SecItemCopyMatching(attributes as CFDictionary, &item)
        if status == errSecItemNotFound { return nil }
        try check(status)
        guard let data = item as? Data else { throw ControllerFailure.storeLocked }
        return data
    }

    func write(_ key: String, value: Data) throws {
        var item = query(key)
        let attributes: [String: Any] = [
            kSecValueData as String: value,
            kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        ]
        let status = SecItemUpdate(item as CFDictionary, attributes as CFDictionary)
        if status == errSecItemNotFound {
            item.merge(attributes) { _, new in new }
            try check(SecItemAdd(item as CFDictionary, nil))
        } else {
            try check(status)
        }
    }

    func remove(_ key: String) throws {
        let status = SecItemDelete(query(key) as CFDictionary)
        if status != errSecItemNotFound { try check(status) }
    }
}
