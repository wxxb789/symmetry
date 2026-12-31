defmodule SymmetryControl.Contracts.RawJsonTest do
  use ExUnit.Case, async: true

  alias SymmetryControl.Contracts.RawJson

  test "accepts bounded well-formed documents" do
    for document <- [
          ~s({"a":1,"b":[true,null,"x"],"c":{"d":-2}}),
          ~s({"max":9007199254740991,"min":-9007199254740991}),
          ~s({"escaped":"\\u00e9","pair":"\\ud83d\\ude00"}),
          " \n\t{\"a\":1}\r\n ",
          ~s({"max":1.7976931348623157e308,"underflow":1e-400})
        ] do
      assert RawJson.scan(document) == :ok, document
    end
  end

  test "rejects each wire defect with its own error class" do
    for {class, documents} <- [
          duplicate_key: [~s({"a":1,"a":2}), ~s({"outer":[{"b":1,"b":2}]})],
          invalid_utf8: ["{\"a\":\"" <> <<0xFF>> <> "\"}", ~s({"a":"\\ud800"}), ~s({"a":"\\udc00"})],
          unsafe_integer: [~s({"n":9007199254740992}), ~s({"n":-9007199254740992})],
          invalid_json: [
            ~s({"a":}),
            ~s({"a":"unterminated}),
            "  \n{",
            ~s({"a":"\\u€"}),
            ~s({"n":1e400}),
            ~s({"n":-1e309}),
            String.duplicate("[", 300) <> String.duplicate("]", 300)
          ],
          trailing_data: [~s({"a":1}garbage), ~s({"a":1}{"b":2})],
          payload_too_large: [String.duplicate(" ", 1_048_577)]
        ],
        document <- documents do
      assert {:error, {^class, _message}} = RawJson.scan(document), "#{class}: #{binary_slice(document, 0, 60)}"
    end
  end
end
