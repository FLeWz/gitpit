(function_definition name: (name) @name) @definition.function
(class_declaration name: (name) @name) @definition.class
(method_declaration name: (name) @name) @definition.method
(program (const_declaration (const_element (name) @name)) @definition.constant)
(program (expression_statement (assignment_expression left: (variable_name) @name)) @definition.variable)
(program (expression_statement (function_call_expression function: (name) @fn arguments: (arguments . (argument (string) @name)))) @definition.constant)
