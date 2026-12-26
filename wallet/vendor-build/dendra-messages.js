// The messages the wallet page may sign, and no other: a payment, the two that move the stake of a miner, and the three that let
// another account move it (x/authz). The page gives this registry and these converters to CosmJS in place of its own lists, so a
// message of another type is refused before anything is asked of a key.
//
// The two stake messages are written here from chain/proto/dendra/jobs/v1/tx.proto: creator = 1, miner_id = 2,
// amount = 3 (uint64, in udndr). They declare no amino name, so their amino type is their address. The bytes are held to
// the chain's by wallet/tests/signing-vectors.json, which both sides recompute.
//
// The three messages of x/authz are narrower here than on the chain, in both directions: what they cannot say is refused when it is
// written and when it is read.
//   MsgGrant  {granter, grantee, type, end}: a GenericAuthorization for a type of `grantable`, with an end in seconds;
//   MsgRevoke {granter, grantee, type}: of any type, since what another page gave has to be taken back too;
//   MsgExec   {grantee, msgs}: exactly one stake message, whose creator is another account.
import { serializeSignDoc } from "@cosmjs/amino";
import { Registry } from "@cosmjs/proto-signing";
import { AminoTypes, createBankAminoConverters } from "@cosmjs/stargate";
import { BinaryReader, BinaryWriter } from "cosmjs-types/binary";
import { GenericAuthorization } from "cosmjs-types/cosmos/authz/v1beta1/authz";
import { MsgExec, MsgGrant, MsgRevoke } from "cosmjs-types/cosmos/authz/v1beta1/tx";
import { MsgSend } from "cosmjs-types/cosmos/bank/v1beta1/tx";
import { TxBody } from "cosmjs-types/cosmos/tx/v1beta1/tx";

const SEND = "/cosmos.bank.v1beta1.MsgSend";
const ADD = "/dendra.jobs.v1.MsgAddStake";
const UNBOND = "/dendra.jobs.v1.MsgUnbondStake";
const GRANT = "/cosmos.authz.v1beta1.MsgGrant";
const REVOKE = "/cosmos.authz.v1beta1.MsgRevoke";
const EXEC = "/cosmos.authz.v1beta1.MsgExec";
const GENERIC = "/cosmos.authz.v1beta1.GenericAuthorization";
const GENERIC_AMINO = "cosmos-sdk/GenericAuthorization";
const LARGEST = (1n << 64n) - 1n;
const LAST_SECOND = 253402300799;     // the end of the year 9999, the last one that a protobuf date can hold

// What one account may let another do, and the only list of it: the encoder, the page and the benches read this one. An
// authorization has no limit of amount, of address or of miner, so this list is the whole protection. MsgUpdateMiner would let
// the other account take the pay of the miner.
export const grantable = Object.freeze([ADD, UNBOND]);

// A BigInt, or its text in decimal figures. A JavaScript number is refused even when it is whole: above 2^53 it has already
// lost figures. Protobuf leaves a zero out and cuts what is too large to 64 bits, so neither may reach the writer.
function wholeAmount(value) {
  const text = typeof value === "bigint" || typeof value === "string" ? String(value) : "";
  if (!/^[1-9][0-9]{0,19}$/.test(text) || BigInt(text) > LARGEST) {
    throw new Error("The amount of a stake message is a whole number of the smallest unit, from 1 to " + LARGEST + ".");
  }
  return BigInt(text);
}
function named(value, what) {
  if (typeof value !== "string" || value === "") throw new Error(what + ".");
  return value;
}
function stake({ creator, minerId, amount }) {
  return { creator: named(creator, "A stake message needs its creator"), minerId: named(minerId, "A stake message needs a miner"), amount: wholeAmount(amount) };
}

const stakeType = {
  fromPartial: stake,
  encode(message, writer = BinaryWriter.create()) {
    const { creator, minerId, amount } = stake(message);
    return writer.uint32(10).string(creator).uint32(18).string(minerId).uint32(24).uint64(amount);
  },
  decode(bytes) {
    const reader = new BinaryReader(bytes), message = {};
    while (reader.pos < reader.len) {
      const tag = reader.uint32();
      if (tag === 10) message.creator = reader.string();
      else if (tag === 18) message.minerId = reader.string();
      else if (tag === 24) message.amount = reader.uint64();
      else throw new Error("A stake message holds a field that this wallet does not know.");
    }
    return stake(message);
  },
};
const stakeConverter = (aminoType) => ({
  aminoType,
  toAmino(message) {
    const { creator, minerId, amount } = stake(message);
    return { creator, miner_id: minerId, amount: String(amount) };
  },
  fromAmino: ({ creator, miner_id, amount }) => stake({ creator, minerId: miner_id, amount }),
});

const pair = ({ granter, grantee }) => ({
  granter: named(granter, "An authorization needs the account that gives it"),
  grantee: named(grantee, "An authorization needs the account that receives it"),
});
function grant({ type, end, ...accounts }) {
  const { granter, grantee } = pair(accounts);
  if (!grantable.includes(type)) throw new Error("This wallet gives no authorization for that.");
  if (!Number.isSafeInteger(end) || end < 1 || end > LAST_SECOND) throw new Error("An authorization needs an end, in whole seconds.");
  if (granter === grantee) throw new Error("An account cannot authorize itself.");
  return { granter, grantee, type, end };
}
function revoke({ type, ...accounts }) {
  return { ...pair(accounts), type: named(type, "An authorization that is taken back needs its type") };
}
function exec({ grantee, msgs }) {
  const account = named(grantee, "An authorized message needs the account that signs it");
  if (!Array.isArray(msgs) || msgs.length !== 1 || !grantable.includes(msgs[0]?.typeUrl)) {
    throw new Error("An authorized message holds exactly one stake message.");
  }
  const [{ typeUrl, value }] = msgs, inner = stake(value);
  if (inner.creator === account) throw new Error("An account moves its own stake without an authorization.");
  return { grantee: account, msgs: [{ typeUrl, value: inner }] };
}

const grantType = {
  fromPartial: grant,
  encode(message, writer = BinaryWriter.create()) {
    const { granter, grantee, type, end } = grant(message);
    const authorization = { typeUrl: GENERIC, value: GenericAuthorization.encode({ msg: type }).finish() };
    return MsgGrant.encode({ granter, grantee, grant: { authorization, expiration: { seconds: BigInt(end), nanos: 0 } } }, writer);
  },
  decode(bytes) {
    const { granter, grantee, grant: given } = MsgGrant.decode(bytes);
    if (given?.authorization?.typeUrl !== GENERIC) throw new Error("This wallet gives no authorization of that kind.");
    return grant({ granter, grantee, type: GenericAuthorization.decode(given.authorization.value).msg,
      end: given.expiration && Number(given.expiration.seconds) });
  },
};
const revokeType = {
  fromPartial: revoke,
  encode(message, writer = BinaryWriter.create()) {
    const { granter, grantee, type } = revoke(message);
    return MsgRevoke.encode({ granter, grantee, msgTypeUrl: type }, writer);
  },
  decode(bytes) {
    const { granter, grantee, msgTypeUrl } = MsgRevoke.decode(bytes);
    return revoke({ granter, grantee, type: msgTypeUrl });
  },
};
const execType = {
  fromPartial: exec,
  encode(message, writer = BinaryWriter.create()) {
    const { grantee, msgs: [{ typeUrl, value }] } = exec(message);
    return MsgExec.encode({ grantee, msgs: [{ typeUrl, value: stakeType.encode(value).finish() }] }, writer);
  },
  decode(bytes) {
    const { grantee, msgs } = MsgExec.decode(bytes);
    return exec({ grantee, msgs: msgs.map(({ typeUrl, value }) => ({ typeUrl, value: grantable.includes(typeUrl) ? stakeType.decode(value) : {} })) });
  },
};

// The chain takes the three in amino too, MsgExec included: this was measured on a disposable chain before it was written.
const grantConverter = {
  aminoType: "cosmos-sdk/MsgGrant",
  toAmino(message) {
    const { granter, grantee, type, end } = grant(message);
    return { granter, grantee, grant: { authorization: { type: GENERIC_AMINO, value: { msg: type } },
      expiration: new Date(end * 1000).toISOString().replace(".000Z", "Z") } };
  },
  fromAmino({ granter, grantee, grant: given }) {
    if (given?.authorization?.type !== GENERIC_AMINO) throw new Error("This wallet gives no authorization of that kind.");
    return grant({ granter, grantee, type: given.authorization.value?.msg, end: Date.parse(given.expiration) / 1000 });
  },
};
const revokeConverter = {
  aminoType: "cosmos-sdk/MsgRevoke",
  toAmino(message) {
    const { granter, grantee, type } = revoke(message);
    return { granter, grantee, msg_type_url: type };
  },
  fromAmino: ({ granter, grantee, msg_type_url }) => revoke({ granter, grantee, type: msg_type_url }),
};
const execConverter = {
  aminoType: "cosmos-sdk/MsgExec",
  toAmino(message) {
    const { grantee, msgs: [{ typeUrl, value }] } = exec(message);
    return { grantee, msgs: [{ type: typeUrl, value: stakeConverter(typeUrl).toAmino(value) }] };
  },
  fromAmino({ grantee, msgs }) {
    if (!Array.isArray(msgs)) throw new Error("An authorized message holds exactly one stake message.");
    return exec({ grantee, msgs: msgs.map(({ type, value }) => ({ typeUrl: type, value: grantable.includes(type) ? stakeConverter(type).fromAmino(value) : {} })) });
  },
};

export const registry = new Registry([[SEND, MsgSend], [ADD, stakeType], [UNBOND, stakeType], [GRANT, grantType], [REVOKE, revokeType], [EXEC, execType]]);
export const aminoTypes = new AminoTypes({
  [SEND]: createBankAminoConverters()[SEND],
  [ADD]: stakeConverter(ADD),
  [UNBOND]: stakeConverter(UNBOND),
  [GRANT]: grantConverter,
  [REVOKE]: revokeConverter,
  [EXEC]: execConverter,
});

// The messages of a document that is about to be signed, read from the document itself, direct or amino. They are written again
// and compared, so a field that this file does not know cannot go unseen.
export function messagesOf(doc) {
  const amino = Array.isArray(doc.msgs);
  if (!amino && !(doc.bodyBytes instanceof Uint8Array)) throw new Error("This wallet cannot read what it is asked to sign.");
  let messages, was, again;
  if (amino) {
    messages = doc.msgs.map((message) => aminoTypes.fromAmino(message));
    [was, again] = [doc.msgs, messages.map((message) => aminoTypes.toAmino(message))].map((msgs) => serializeSignDoc({ ...doc, msgs }));
  } else {
    const body = TxBody.decode(doc.bodyBytes);
    messages = body.messages.map(({ typeUrl, value }) => ({ typeUrl, value: registry.decode({ typeUrl, value }) }));
    [was, again] = [doc.bodyBytes, registry.encodeTxBody({ messages, memo: body.memo })];
  }
  if (was.length !== again.length || was.some((byte, i) => byte !== again[i])) throw new Error("The document holds something that this wallet does not sign.");
  return messages;
}
