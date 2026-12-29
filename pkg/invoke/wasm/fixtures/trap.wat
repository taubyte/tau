;; A guest that traps: a handler whose `handle`, and a dns resolver whose
;; `resolve`, each reach `unreachable` once their arguments are lowered.
;;
;; wasm-tools parse trap.wat -o trap.wasm
(component
  (core module $m
    (memory (export "memory") 1)
    (global $bump (mut i32) (i32.const 1024))
    (func (export "cabi_realloc") (param i32 i32 i32 i32) (result i32)
      (local $at i32)
      (local.set $at
        (i32.and
          (i32.add (global.get $bump) (i32.sub (local.get 2) (i32.const 1)))
          (i32.sub (i32.const 0) (local.get 2))))
      (global.set $bump (i32.add (local.get $at) (local.get 3)))
      (local.get $at))
    (func (export "handle") (param i32 i32 i32 i32 i32 i32 i32 i32) (result i32)
      unreachable)
    (func (export "resolve") (param i32 i32 i32 i32) (result i32)
      unreachable))
  (core instance $i (instantiate $m))
  (type $header' (record (field "name" string) (field "value" string)))
  (export $header "header" (type $header'))
  (type $request' (record (field "method" string) (field "path" string) (field "headers" (list $header)) (field "body" (list u8))))
  (export $request "request" (type $request'))
  (type $response' (record (field "status" u16) (field "headers" (list $header)) (field "body" (list u8))))
  (export $response "response" (type $response'))
  (func $handle (param "req" $request) (result $response)
    (canon lift (core func $i "handle") (memory $i "memory") (realloc (func $i "cabi_realloc"))))
  (export "handle" (func $handle))
  (type $question' (record (field "name" string) (field "type" string)))
  (export $question "question" (type $question'))
  (type $answer' (variant (case "records" (list string)) (case "empty") (case "absent")))
  (export $answer "answer" (type $answer'))
  (func $resolve (param "q" $question) (result $answer)
    (canon lift (core func $i "resolve") (memory $i "memory") (realloc (func $i "cabi_realloc"))))
  (export "resolve" (func $resolve)))
