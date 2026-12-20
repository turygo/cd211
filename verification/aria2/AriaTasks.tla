----------------------------- MODULE AriaTasks -----------------------------
EXTENDS Naturals
\* 同步：00020_aria2_tasks.sql、repository_aria2.go、reconcile.go，基于 c1fb6a1。
\* 同一哈希、两代任务、两个分类、两次目录变更、一个 RPC 和一个异步观察。
\* 每个事务是原子步骤；RPC 读与写、工作租约与返回结果之间均允许交错。
VARIABLES row, rpc, claim, stale
vars == <<row, rpc, claim, stale>>
Empty == [gid |-> 0]
Init == /\ row = [gid |-> 1, cat |-> 1, version |-> 0, dir |-> 0, state |-> "active"]
        /\ rpc = Empty /\ claim = Empty /\ stale = FALSE
ReadRPC == /\ rpc.gid = 0 /\ row.state # "deleted"
           /\ rpc' = row /\ UNCHANGED <<row, claim, stale>>
Control == /\ rpc.gid # 0
           /\ rpc' = Empty /\ UNCHANGED claim
           /\ LET ok == rpc.gid = row.gid /\ rpc.cat = row.cat /\ rpc.version = row.version
                  move == rpc.state = "complete"
                  valid == ok /\ (~move \/ (row.dir = rpc.dir /\ row.state = "complete" /\ row.dir < 2))
              IN /\ row' = IF ~valid THEN row ELSE IF move THEN [row EXCEPT !.dir = @ + 1]
                            ELSE [row EXCEPT !.state = "deleted", !.version = @ + 1]
                 /\ stale' = stale \/ (row' # row /\ (rpc.gid # row.gid \/ rpc.cat # row.cat \/ rpc.version # row.version \/ (move /\ rpc.dir # row.dir)))
Lease == /\ claim.gid = 0 /\ row.state = "active"
         /\ row' = [row EXCEPT !.version = @ + 1] /\ claim' = row'
         /\ UNCHANGED <<rpc, stale>>
Finish == /\ claim.gid # 0 /\ claim' = Empty /\ UNCHANGED rpc
          /\ row' = IF claim.version = row.version /\ row.state = "active"
                    THEN [row EXCEPT !.state = "complete", !.version = @ + 1] ELSE row
          /\ stale' = stale \/ (row' # row /\ claim # row)
Other == /\ UNCHANGED <<rpc, claim, stale>>
         /\ \/ /\ row.state # "deleted"
               /\ row' \in {[row EXCEPT !.cat = 3 - @, !.version = @ + 1],
                            [row EXCEPT !.state = "deleted", !.version = @ + 1]}
            \/ /\ row.state = "deleted" /\ row.gid = 1
               /\ row' = [row EXCEPT !.state = "active", !.gid = 2, !.version = @ + 1, !.dir = 0]
Next == ReadRPC \/ Control \/ Lease \/ Finish \/ Other
Bound == row.version <= 6
Safe == ~stale /\ (row.state = "active" => row.dir = 0)
Spec == Init /\ [][Next]_vars
=============================================================================
