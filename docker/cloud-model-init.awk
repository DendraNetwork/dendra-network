# Render the mainnet kit's model-init command and its release-owned pins at build time.
# Fail the build if the Compose layout changes. Pod settings supply the other variables.
BEGIN { print "export DENDRA_MODEL_FETCH=/usr/local/bin/dendra-miner" }
$0 == "  model-init:" { service = 1; next }
service && /^  [^ #]/ { service = 0 }
!service { next }
block && !/^        / { print "'"; block = 0 }
/^      DENDRA_MODEL_(PINS|MANIFESTS|INDEX_PINS): \|$/ {
    sub(/^      /, ""); sub(/: \|$/, "")
    print $0 "='"; block = 1; pins++; next
}
block { sub(/^        /, ""); print; next }
/^      DENDRA_EMBED_(PIN|MANIFEST|INDEX_PIN): "[a-z0-9 -]*"$/ {
    sub(/^      /, ""); sub(/: "/, "='"); sub(/"$/, "'"); print; pins++; next
}
$0 == "      - |" { command = 1; next }
command && !/^        / { command = 0 }
command { sub(/^        /, ""); gsub(/\$\$/, "$"); print; lines++ }
END { if (pins != 6 || lines == 0) exit 1 }
