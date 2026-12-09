defmodule SymmetryControl.VaultTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Vault

  @key_a :binary.copy(<<0xA1>>, 32)
  @key_b :binary.copy(<<0xB2>>, 32)

  test "every ring entry carries a distinct stable ciphertext tag" do
    ciphers = Vault.ciphers!(primary: %{id: "key-a", key: @key_a}, retired: [%{id: "key-b", key: @key_b}])

    tags =
      Enum.map(ciphers, fn {_label, {_module, opts}} ->
        Keyword.fetch!(opts, :tag)
      end)

    assert tags == ["AES.GCM.V1.key-a", "AES.GCM.V1.key-b"]
    assert length(Enum.uniq(tags)) == 2
  end

  test "a rotated ring still decrypts ciphertext written by the retired key" do
    before = Vault.ciphers!(primary: %{id: "key-a", key: @key_a}, retired: [])
    rotated = Vault.ciphers!(primary: %{id: "key-b", key: @key_b}, retired: [%{id: "key-a", key: @key_a}])

    ciphertext = Cloak.Vault.encrypt!(%{ciphers: before}, "pre-rotation secret")

    assert {:ok, "pre-rotation secret"} = Cloak.Vault.decrypt(%{ciphers: rotated}, ciphertext)

    reencrypted = Cloak.Vault.encrypt!(%{ciphers: rotated}, "pre-rotation secret")
    assert {:ok, "pre-rotation secret"} = Cloak.Vault.decrypt(%{ciphers: rotated}, reencrypted)
  end

  test "duplicate key ids are rejected" do
    assert_raise ArgumentError, fn ->
      Vault.ciphers!(primary: %{id: "same", key: @key_a}, retired: [%{id: "same", key: @key_b}])
    end
  end

  test "vault config errors never leak raw key bytes" do
    secret_bytes = "SUPER_SECRET_32_BYTE_VAULT_KEY!!"

    error =
      assert_raise ArgumentError, fn ->
        Vault.ciphers!(primary: %{id: "", key: secret_bytes}, retired: [])
      end

    refute error.message =~ secret_bytes
    refute error.message =~ "SUPER_SECRET"
    assert error.message =~ "missing/empty id"
    assert error.message =~ "key_bytes=32"
  end
end
