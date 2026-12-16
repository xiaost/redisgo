package redisgo

import (
	"go/types"
	"reflect"
	"strings"
	"testing"
)

// goRedisClient is the method set of *redis.Client of go-redis v9.24.1;
// redigoConn and redigoPool are those of redis.Conn and *redis.Pool of redigo v1.9.3.
const (
	goRedisClient = `
ACLCat ACLCatArgs ACLDelUser ACLDryRun ACLGenPass ACLGetUser ACLList ACLLog ACLLogReset ACLSetUser ACLUsers ACLWhoAmI
ARCount ARDel ARDelRange ARGet ARGetRange ARGrep ARGrepWithValues ARInfo ARInfoFull ARInsert ARLastItems ARLen ARMGet ARMSet
ARNext AROpAnd AROpMatch AROpMax AROpMin AROpOr AROpSum AROpUsed AROpXor ARRing ARScan ARSeek ARSet AddHook Append
AsyncAutoPipeline AsyncAutoPipelineWithOptions AutoPipeline AutoPipelineWithOptions BFAdd BFCard BFExists BFInfo BFInfoArg
BFInfoCapacity BFInfoExpansion BFInfoFilters BFInfoItems BFInfoSize BFInsert BFLoadChunk BFMAdd BFMExists BFReserve
BFReserveExpansion BFReserveNonScaling BFReserveWithArgs BFScanDump BLMPop BLMove BLMoveM BLPop BRPop BRPopLPush BZMPop BZMove
BZMoveCount BZPopMax BZPopMin BackupAbort BackupCleanup BackupList BackupSeal BackupStart BackupStatus BgRewriteAOF BgSave
BitCount BitField BitFieldRO BitOpAnd BitOpAndOr BitOpDiff BitOpDiff1 BitOpNot BitOpOne BitOpOr BitOpXor BitPos BitPosSpan
BitRangeIntArray BitRangeIntArrayWithOptions BlessClear BlessGet BlessScan BlessSet CFAdd CFAddNX CFCompact CFCount CFDel
CFExists CFInfo CFInsert CFInsertNX CFLoadChunk CFMExists CFReserve CFReserveBucketSize CFReserveExpansion
CFReserveMaxIterations CFReserveWithArgs CFScanDump CMSIncrBy CMSInfo CMSInitByDim CMSInitByDimCellSize CMSInitByProb
CMSInitByProbCellSize CMSMerge CMSMergeWithWeight CMSQuery CSCRefreshStats CSCStats ClientGetName ClientID ClientInfo
ClientKill ClientKillByFilter ClientList ClientMaintNotifications ClientPause ClientTracking ClientTrackingOff
ClientTrackingOn ClientUnblock ClientUnblockWithError ClientUnpause Close ClusterAddSlots ClusterAddSlotsRange
ClusterCountFailureReports ClusterCountKeysInSlot ClusterDelSlots ClusterDelSlotsRange ClusterFailover ClusterForget
ClusterGetKeysInSlot ClusterInfo ClusterKeySlot ClusterLinks ClusterMeet ClusterMyID ClusterMyShardID ClusterNodes
ClusterReplicate ClusterResetHard ClusterResetSoft ClusterSaveConfig ClusterShards ClusterSlaves ClusterSlotStats
ClusterSlotStatsOrderBy ClusterSlots Command CommandGetKeys CommandGetKeysAndFlags CommandList ConfigGet ConfigResetStat
ConfigRewrite ConfigSet Conn Copy DBSize DebugObject Decr DecrBy Del DelExArgs Digest Do DoRaw DoRawWriteTo Dump Echo
EphemeralConn Eval EvalRO EvalSha EvalShaRO Exists Expire ExpireAt ExpireGT ExpireLT ExpireNX ExpireTime ExpireXX FCall
FCallRO FCallRo FTAggregate FTAggregateWithArgs FTAliasAdd FTAliasDel FTAliasList FTAliasUpdate FTAlter FTConfigGet
FTConfigSet FTCreate FTCursorDel FTCursorRead FTDictAdd FTDictDel FTDictDump FTDropIndex FTDropIndexWithArgs FTExplain
FTExplainCli FTExplainWithArgs FTHybrid FTHybridWithArgs FTInfo FTSearch FTSearchWithArgs FTSpellCheck FTSpellCheckWithArgs
FTSynDump FTSynUpdate FTSynUpdateWithArgs FTTagVals FT_List FlushAll FlushAllAsync FlushDB FlushDBAsync FunctionDelete
FunctionDump FunctionFlush FunctionFlushAsync FunctionKill FunctionList FunctionLoad FunctionLoadReplace FunctionRestore
FunctionStats GeoAdd GeoDist GeoHash GeoPos GeoRadius GeoRadiusByMember GeoRadiusByMemberStore GeoRadiusStore GeoSearch
GeoSearchLocation GeoSearchStore Get GetBit GetDel GetEx GetMaintNotificationsManager GetPushNotificationHandler GetRange
GetSet GetToBuffer HDel HExists HExpire HExpireAt HExpireAtWithArgs HExpireTime HExpireWithArgs HGet HGetAll HGetDel HGetEX
HGetEXWithArgs HImportDiscard HImportDiscardAll HImportPrepare HImportSet HIncrBy HIncrByFloat HKeys HLen HMGet HMSet
HPExpire HPExpireAt HPExpireAtWithArgs HPExpireTime HPExpireWithArgs HPTTL HPersist HRandField HRandFieldWithValues HScan
HScanNoValues HSet HSetEX HSetEXWithArgs HSetNX HStrLen HTTL HVals HotKeysGet HotKeysReset HotKeysStart HotKeysStop Incr
IncrBy IncrByFloat IncrEXFloat IncrEXInt Info InfoMap JSONArrAppend JSONArrIndex JSONArrIndexWithArgs JSONArrInsert JSONArrLen
JSONArrPop JSONArrTrim JSONArrTrimWithArgs JSONClear JSONDebugMemory JSONDel JSONForget JSONGet JSONGetWithArgs JSONMGet
JSONMSet JSONMSetArgs JSONMerge JSONNumIncrBy JSONObjKeys JSONObjLen JSONSet JSONSetMode JSONSetWithArgs JSONStrAppend
JSONStrLen JSONToggle JSONType Keys LCS LIndex LInsert LInsertAfter LInsertBefore LLen LMPop LMove LMoveM LPop LPopCount LPos
LPosCount LPush LPushX LRange LRem LSet LTrim LastSave Latency LatencyReset MGet MSet MSetEX MSetNX MemoryUsage Migrate
ModuleLoadex Monitor Move NewAggregateBuilder NewAliasBuilder NewCreateIndexBuilder NewCursorBuilder NewDictBuilder
NewDropIndexBuilder NewExplainBuilder NewSearchBuilder NewSearchInfoBuilder NewSpellCheckBuilder NewSynUpdateBuilder
NewTagValsBuilder NodeAddress ObjectEncoding ObjectFreq ObjectIdleTime ObjectRefCount Options PExpire PExpireAt PExpireTime
PFAdd PFCount PFMerge PSubscribe PTTL Persist Ping Pipeline Pipelined PoolStats Process PubSubChannels PubSubNumPat
PubSubNumSub PubSubShardChannels PubSubShardNumSub Publish Quit RPop RPopCount RPopLPush RPush RPushX RandomKey ReadOnly
ReadWrite RegisterPushNotificationHandler Rename RenameNX ReplicaOf Restore RestoreReplace SAdd SAddEX SAddEXWithArgs SCard
SDiff SDiffCard SDiffStore SExpire SExpireAt SExpireAtWithArgs SExpireTime SExpireWithArgs SInter SInterCard SInterStore
SIsMember SMIsMember SMembers SMembersMap SMove SPExpire SPExpireAt SPExpireAtWithArgs SPExpireTime SPExpireWithArgs SPTTL
SPersist SPop SPopN SPublish SRandMember SRandMemberN SRem SScan SSubscribe STTL SUnion SUnionCard SUnionStore Save Scan
ScanType ScriptExists ScriptFlush ScriptKill ScriptLoad Set SetArgs SetBit SetEx SetFromBuffer SetIFDEQ SetIFDEQGet SetIFDNE
SetIFDNEGet SetIFEQ SetIFEQGet SetIFNE SetIFNEGet SetNX SetRange SetXX Shutdown ShutdownNoSave ShutdownSave SlaveOf
SlowLogGet SlowLogLen SlowLogReset Sort SortInterfaces SortRO SortStore StrLen String Subscribe Sync TDigestAdd TDigestByRank
TDigestByRevRank TDigestCDF TDigestCreate TDigestCreateWithCompression TDigestInfo TDigestMax TDigestMerge TDigestMin
TDigestQuantile TDigestRank TDigestReset TDigestRevRank TDigestTrimmedMean TSAdd TSAddWithArgs TSAlter TSCreate TSCreateRule
TSCreateRuleWithArgs TSCreateWithArgs TSDecrBy TSDecrByWithArgs TSDel TSDeleteRule TSGet TSGetWithArgs TSIncrBy TSIncrByWithArgs
TSInfo TSInfoWithArgs TSMAdd TSMGet TSMGetWithArgs TSMRange TSMRangeWithArgs TSMRevRange TSMRevRangeWithArgs TSNRange
TSNRangeWithArgs TSNRevRange TSNRevRangeWithArgs TSQueryIndex TSQueryLabelValues TSQueryLabels TSRange TSRangeWithArgs TSRead
TSReadWithArgs TSRevRange TSRevRangeWithArgs TTL Time TopKAdd TopKCount TopKIncrBy TopKInfo TopKList TopKListWithCount
TopKQuery TopKReserve TopKReserveWithOptions Touch TxPipeline TxPipelined Type Unlink VAdd VAddWithArgs VCard VClearAttributes
VDim VEmb VGetAttr VInfo VIsMember VLinks VLinksWithScores VRandMember VRandMemberCount VRange VRem VSetAttr VSim VSimWithArgs
VSimWithArgsWithAttribs VSimWithArgsWithScores VSimWithArgsWithScoresWithAttribs VSimWithScores Wait WaitAOF Watch WithTimeout
XAck XAckDel XAdd XAutoClaim XAutoClaimJustID XAutoClaimWithDeleted XCfgSet XClaim XClaimJustID XDel XDelEx XGroupCreate
XGroupCreateConsumer XGroupCreateMkStream XGroupDelConsumer XGroupDestroy XGroupSetID XInfoConsumers XInfoGroups XInfoStream
XInfoStreamFull XLen XNack XPending XPendingExt XRange XRangeN XRead XReadGroup XReadStreams XRevRange XRevRangeN XTrimMaxLen
XTrimMaxLenApprox XTrimMaxLenApproxMode XTrimMaxLenMode XTrimMinID XTrimMinIDApprox XTrimMinIDApproxMode XTrimMinIDMode ZAdd
ZAddArgs ZAddArgsIncr ZAddGT ZAddLT ZAddNX ZAddXX ZCard ZCount ZDiff ZDiffStore ZDiffWithScores ZIncrBy ZInter ZInterCard
ZInterStore ZInterWithScores ZLexCount ZMPop ZMScore ZMove ZMoveByScore ZMoveByScoreCount ZMoveCount ZMoveMember
ZMoveMemberWithArgs ZPopMax ZPopMin ZRandMember ZRandMemberWithScores ZRange ZRangeArgs ZRangeArgsWithScores ZRangeByLex
ZRangeByScore ZRangeByScoreWithScores ZRangeStore ZRangeWithScores ZRank ZRankWithScore ZRem ZRemRangeByLex ZRemRangeByRank
ZRemRangeByScore ZRevRange ZRevRangeByLex ZRevRangeByScore ZRevRangeByScoreWithScores ZRevRangeWithScores ZRevRank
ZRevRankWithScore ZScan ZScore ZUnion ZUnionStore ZUnionWithScores`
	redigoConn = `Close Do Err Flush Receive Send`
	redigoPool = `ActiveCount Close Get GetContext IdleCount Stats`
)

func TestUnexportedMethodNames(t *testing.T) {
	src := loadSource(t)
	taken := map[string]string{}
	for what, names := range map[string]string{
		"(*redis.Client) of go-redis": goRedisClient,
		"redis.Conn of redigo":        redigoConn,
		"(*redis.Pool) of redigo":     redigoPool,
	} {
		for _, name := range strings.Fields(names) {
			taken[strings.ToLower(name)] = name + " of " + what
		}
	}
	checked := 0
	for _, name := range src.pkg.Scope().Names() {
		if tn, ok := src.pkg.Scope().Lookup(name).(*types.TypeName); ok && tn.Exported() {
			for _, typ := range []types.Type{tn.Type(), types.NewPointer(tn.Type())} {
				ms := types.NewMethodSet(typ)
				for i := range ms.Len() {
					if m := ms.At(i).Obj(); !m.Exported() && m.Pkg() == src.pkg {
						checked++
						if other, ok := taken[strings.ToLower(m.Name())]; ok {
							t.Errorf("%s.%s has the name of %s: rename it", name, m.Name(), other)
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no unexported method")
	}
}

func TestClientConnSymmetry(t *testing.T) {
	clientOnly := map[string]bool{
		"Stats": true, "Dial": true, "WithConn": true,
		"Subscribe": true, "PSubscribe": true, "Monitor": true,
	}
	connOnly := map[string]bool{"NetConn": true, "Err": true}
	ct, nt := reflect.TypeFor[*Client](), reflect.TypeFor[*Conn]()
	methods := func(rt reflect.Type) map[string]reflect.Method {
		m := make(map[string]reflect.Method, rt.NumMethod())
		for i := range rt.NumMethod() {
			md := rt.Method(i)
			m[md.Name] = md
		}
		return m
	}
	cm, nm := methods(ct), methods(nt)
	for name := range clientOnly {
		if _, ok := cm[name]; !ok {
			t.Errorf("clientOnly lists %s, which *Client does not have", name)
		}
		if _, ok := nm[name]; ok {
			t.Errorf("clientOnly lists %s, which *Conn also has", name)
		}
	}
	for name := range connOnly {
		if _, ok := nm[name]; !ok {
			t.Errorf("connOnly lists %s, which *Conn does not have", name)
		}
		if _, ok := cm[name]; ok {
			t.Errorf("connOnly lists %s, which *Client also has", name)
		}
	}
	sameSig := func(a, b reflect.Type) bool {
		if a.IsVariadic() != b.IsVariadic() || a.NumIn() != b.NumIn() || a.NumOut() != b.NumOut() {
			return false
		}
		for i := 1; i < a.NumIn(); i++ {
			if a.In(i) != b.In(i) {
				return false
			}
		}
		for i := range a.NumOut() {
			if a.Out(i) != b.Out(i) {
				return false
			}
		}
		return true
	}
	for name, md := range cm {
		if clientOnly[name] {
			continue
		}
		other, ok := nm[name]
		if !ok {
			t.Errorf("*Client.%s has no counterpart on *Conn", name)
			continue
		}
		if !sameSig(md.Type, other.Type) {
			t.Errorf("%s signature mismatch: *Client has %s, *Conn has %s", name, md.Type, other.Type)
		}
	}
	for name := range nm {
		if connOnly[name] {
			continue
		}
		if _, ok := cm[name]; !ok {
			t.Errorf("*Conn.%s has no counterpart on *Client", name)
		}
	}
}
